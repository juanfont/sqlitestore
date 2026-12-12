package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/sessions"
)

// watched is a database that notes the rows each write changes and its deadline.
type watched struct {
	*sql.DB
	changed  []int64
	deadline bool
}

func (d *watched) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	_, d.deadline = ctx.Deadline()
	res, err := d.DB.ExecContext(ctx, query, args...)
	if err == nil {
		n, _ := res.RowsAffected()
		d.changed = append(d.changed, n)
	}
	return res, err
}

// After a change of Domain or Path the browser still sends the cookie from before it,
// and may send it first.
func TestAnEndedSessionsCookieDoesntHideTheLiveOne(t *testing.T) {
	s := newStore(t, openDB(t))
	old := login(t, s, "alice")
	r := request(old)
	if err := s.Delete(r, httptest.NewRecorder(), get(t, s, r)); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, request(old, login(t, s, "alice"))).Values["user"]; got != "alice" {
		t.Errorf("user = %v, want alice", got)
	}
}

func TestOnlySoManyCookiesAreRead(t *testing.T) {
	s := newStore(t, openDB(t))
	real := login(t, s, "alice")
	junk := &http.Cookie{Name: cookieName, Value: "junk"}
	for before, want := range map[int]any{maxCookies - 1: "alice", maxCookies: nil} {
		cookies := append(slices.Repeat([]*http.Cookie{junk}, before), real)
		if got := get(t, s, request(cookies...)).Values["user"]; got != want {
			t.Errorf("after %d others: user = %v, want %v", before, got, want)
		}
	}
}

// One long write would keep logins and logouts waiting past their busy timeout.
func TestCleanupDeletesInBatches(t *testing.T) {
	db := &watched{DB: openDB(t)}
	s, err := New(db, "sessions", time.Hour, hashKey, blockKey)
	if err != nil {
		t.Fatal(err)
	}
	const rows = 2*cleanupBatch + 1
	if _, err := db.Exec(`WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < ?)
		INSERT INTO sessions (id, data, created_at, expires_at) SELECT x, '', 1, 1 FROM c`, rows); err != nil {
		t.Fatal(err)
	}
	db.changed = nil
	n, err := s.Cleanup(context.Background())
	if err != nil || n != rows || count(t, db.DB) != 0 {
		t.Errorf("Cleanup = %d, %v, and %d rows are left; want %d and none", n, err, count(t, db.DB), rows)
	}
	if want := []int64{cleanupBatch, cleanupBatch, 1}; !slices.Equal(db.changed, want) {
		t.Errorf("deleted %v at a time, want %v", db.changed, want)
	}
}

// It outlives the client, and not a database that never answers.
func TestDeleteHasADeadline(t *testing.T) {
	db := &watched{DB: openDB(t)}
	s, err := New(db, "sessions", time.Hour, hashKey, blockKey)
	if err != nil {
		t.Fatal(err)
	}
	r := request(login(t, s, "alice"))
	if err := s.Delete(r, httptest.NewRecorder(), get(t, s, r)); err != nil {
		t.Fatal(err)
	}
	if !db.deadline {
		t.Error("Delete can wait for ever")
	}
}

// A Save after the renewal mustn't make the store forget the ID a running logout holds.
func TestDeleteEndsASessionRenewedAndSavedMeanwhile(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	c := login(t, s, "alice")
	logout, stepUp := request(c), request(c)
	ending := get(t, s, logout)

	w := httptest.NewRecorder()
	if err := s.Renew(stepUp, w, get(t, s, stepUp)); err != nil {
		t.Fatal(err)
	}
	login(t, s, "alice", lastCookie(t, w))
	if err := s.Delete(logout, httptest.NewRecorder(), ending); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db); n != 0 {
		t.Errorf("logged out, and %d rows are left", n)
	}
}

// A browser drops a cookie only when told with the Path and Domain it was set with, and
// a __Host- one only with Secure.
func TestDeleteEmptiesTheSessionAndDropsItsCookie(t *testing.T) {
	s := newStore(t, openDB(t))
	s.Options = &sessions.Options{Path: "/app", Domain: "example.com", MaxAge: 600, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode}
	r, w := request(login(t, s, "alice")), httptest.NewRecorder()
	session := get(t, s, r)
	if err := s.Delete(r, w, session); err != nil {
		t.Fatal(err)
	}
	if session.ID != "" || !session.IsNew || len(session.Values) != 0 {
		t.Errorf("ID set: %v, IsNew = %v, Values = %v; want an empty new session", session.ID != "", session.IsNew, session.Values)
	}
	c := lastCookie(t, w)
	if c.MaxAge >= 0 || c.Path != "/app" || c.Domain != "example.com" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode {
		t.Errorf("the browser keeps the cookie: %s", c.Raw)
	}
}

// What a login does with a session it can't read: Renew puts a good one in its place.
func TestRenewReplacesUnreadableValues(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	old := login(t, s, "alice")
	if _, err := db.Exec("UPDATE sessions SET data = 'unreadable'"); err != nil {
		t.Fatal(err)
	}
	r, w := request(old), httptest.NewRecorder()
	session, err := s.Get(r, cookieName)
	if !errors.Is(err, ErrUndecodable) {
		t.Fatalf("err = %v, want ErrUndecodable", err)
	}
	session.Values["user"] = "alice"
	if err := s.Renew(r, w, session); err != nil {
		t.Fatal(err)
	}
	if got := userOf(t, s, lastCookie(t, w)); got != "alice" || userOf(t, s, old) != nil || count(t, db) != 1 {
		t.Errorf("user = %v, %d rows; want alice's session alone", got, count(t, db))
	}
}

// The README's setup: WAL, a busy timeout and as many connections as it takes.
func TestLogoutWinsWithManyConnections(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "sessions.db")+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := newStore(t, db)
	for range 30 {
		c := login(t, s, "alice")
		var requests []func() error
		for _, end := range []func(*http.Request, http.ResponseWriter, *sessions.Session) error{s.Delete, s.Renew, s.Save, s.Save, s.Save} {
			r := request(c)
			session := get(t, s, r) // all read it before any changes it
			requests = append(requests, func() error { return end(r, httptest.NewRecorder(), session) })
		}
		var wg sync.WaitGroup
		for _, run := range requests {
			wg.Go(func() {
				if err := run(); err != nil && !errors.Is(err, ErrGone) {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if n := count(t, db); n != 0 {
			t.Fatalf("logged out, and %d rows are left", n)
		}
	}
}
