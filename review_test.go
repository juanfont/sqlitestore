package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/gob"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// failing is a database whose writes fail while broken, as a locked one's do.
type failing struct {
	*sql.DB
	broken bool
}

func (f *failing) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if f.broken {
		return nil, errors.New("database is locked")
	}
	return f.DB.ExecContext(ctx, query, args...)
}

func TestAFailedDeleteCanBeTriedAgain(t *testing.T) {
	db := &failing{DB: openDB(t)}
	s, err := New(db, "sessions", time.Hour, hashKey, blockKey)
	if err != nil {
		t.Fatal(err)
	}
	c := login(t, s, "alice")
	r, w := request(c), httptest.NewRecorder()
	session := get(t, s, r)

	db.broken = true
	if err := s.Delete(r, w, session); err == nil {
		t.Error("the row couldn't be deleted and Delete says nothing")
	}
	if len(w.Result().Cookies()) != 0 {
		t.Error("the browser was told to drop the cookie of a live session")
	}
	db.broken = false
	if err := s.Delete(r, w, session); err != nil {
		t.Fatal(err)
	}
	if got := userOf(t, s, c); got != nil {
		t.Errorf("after the second try the cookie still opens %v's session", got)
	}
}

func TestDeleteEndsASessionRenewedMeanwhile(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	c := login(t, s, "alice")
	logout, stepUp := request(c), request(c)
	ending, renewing := get(t, s, logout), get(t, s, stepUp)

	w := httptest.NewRecorder()
	if err := s.Renew(stepUp, w, renewing); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(logout, httptest.NewRecorder(), ending); err != nil {
		t.Fatal(err)
	}
	if got := userOf(t, s, lastCookie(t, w)); got != nil || count(t, db) != 0 {
		t.Errorf("logged out, and the renewed cookie opens %v's session", got)
	}
}

func TestSavingDoesntReviveAnExpiredSession(t *testing.T) {
	s := newStore(t, openDB(t))
	c := login(t, s, "alice")
	r := request(c)
	session := get(t, s, r)
	at(s, 2*time.Hour)
	w := httptest.NewRecorder()
	if err := session.Save(r, w); !errors.Is(err, ErrGone) {
		t.Errorf("err = %v, want ErrGone", err)
	}
	if got := userOf(t, s, c); got != nil {
		t.Errorf("the cookie opens %v's session again", got)
	}
}

type forgotten struct{ Name string }

func TestValuesThatDontDecodeAreReportedAndCanBeDeleted(t *testing.T) {
	gob.Register(forgotten{})
	db := openDB(t)
	s := newStore(t, db)
	r, w := request(), httptest.NewRecorder()
	session := get(t, s, r)
	session.Values["user"] = forgotten{"alice"}
	if err := session.Save(r, w); err != nil {
		t.Fatal(err)
	}
	// As a release that no longer knows the type finds it.
	if _, err := db.Exec("UPDATE sessions SET data = 'unreadable'"); err != nil {
		t.Fatal(err)
	}
	r = request(lastCookie(t, w))
	session, err := s.Get(r, cookieName)
	if !errors.Is(err, ErrUndecodable) {
		t.Fatalf("err = %v, want ErrUndecodable", err)
	}
	if err := s.Delete(r, httptest.NewRecorder(), session); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db); n != 0 {
		t.Errorf("%d rows, want 0", n)
	}
}

// Someone who can write to the database still can't become someone else.
func TestValuesCopiedToAnotherRowDontOpen(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	mallory := login(t, s, "mallory")
	var row string
	if err := db.QueryRow("SELECT id FROM sessions").Scan(&row); err != nil {
		t.Fatal(err)
	}
	login(t, s, "admin")
	if _, err := db.Exec("UPDATE sessions SET data = (SELECT data FROM sessions WHERE id != ?) WHERE id = ?", row, row); err != nil {
		t.Fatal(err)
	}
	session, err := s.Get(request(mallory), cookieName)
	if !errors.Is(err, ErrUndecodable) || len(session.Values) != 0 {
		t.Errorf("err = %v, Values = %v; want ErrUndecodable and none", err, session.Values)
	}
}

// A sibling subdomain can plant a cookie the browser sends first.
func TestAJunkCookieDoesntHideTheRealOne(t *testing.T) {
	s := newStore(t, openDB(t))
	junk := &http.Cookie{Name: cookieName, Value: "junk"}
	if got := get(t, s, request(junk, login(t, s, "alice"))).Values["user"]; got != "alice" {
		t.Errorf("user = %v, want alice", got)
	}
}

func TestWipingTheCallersKeysChangesNothing(t *testing.T) {
	db := openDB(t)
	h, b := []byte(strings.Clone(string(hashKey))), []byte(strings.Clone(string(blockKey)))
	s := newStore(t, db, h, b)
	clear(h)
	clear(b)
	if got := userOf(t, newStore(t, db), login(t, s, "alice")); got != "alice" {
		t.Error("the store signs with the caller's wiped key")
	}
}

func TestShortHashKeysAreRefused(t *testing.T) {
	if _, err := New(openDB(t), "sessions", time.Hour, hashKey[:31]); err == nil {
		t.Error("want an error for a 31-byte hash key")
	}
}

func TestOlderKeysStillOpenSessions(t *testing.T) {
	db := openDB(t)
	c := login(t, newStore(t, db), "alice")
	newHash, newBlock := []byte(strings.Repeat("h", 32)), []byte(strings.Repeat("b", 32))
	if got := userOf(t, newStore(t, db, newHash, newBlock, hashKey, blockKey), c); got != "alice" {
		t.Errorf("user = %v, want alice", got)
	}
}

// gorilla reads a MaxAge of 0 as a cookie for the browser's session. The store can't
// know when that ends, and ending the login instead would be a silent surprise.
func TestAZeroMaxAgeIsAnError(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	r, w := request(login(t, s, "alice")), httptest.NewRecorder()
	session := get(t, s, r)
	session.Options.MaxAge = 0
	if err := session.Save(r, w); err == nil || len(w.Result().Cookies()) != 0 || count(t, db) != 1 {
		t.Errorf("err = %v, %d cookies, %d rows; want an error and nothing changed", err, len(w.Result().Cookies()), count(t, db))
	}
}

func TestOversizedCookiesArentDecoded(t *testing.T) {
	s := newStore(t, openDB(t))
	value, err := s.Codecs[0].Encode(cookieName, strings.Repeat("x", maxCookie))
	if err != nil {
		t.Fatal(err)
	}
	if ids := s.cookieIDs(request(&http.Cookie{Name: cookieName, Value: value}), cookieName); len(ids) != 0 {
		t.Error("a cookie over the limit was decoded")
	}
}

func TestIDsHaveEnoughBits(t *testing.T) {
	s := newStore(t, openDB(t))
	seen := map[string]bool{}
	for range 100 {
		id := get(t, s, request(login(t, s, "alice"))).ID
		if len(id) < 26 || seen[id] { // 26 base32 characters, 130 bits
			t.Fatalf("ID of %d characters, seen before: %v", len(id), seen[id])
		}
		seen[id] = true
	}
}
