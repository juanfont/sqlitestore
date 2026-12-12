package sqlitestore

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

// at puts the store's clock d from now.
func at(s *Store, d time.Duration) {
	s.now = func() time.Time { return time.Now().Add(d) }
}

func TestSessionsExpire(t *testing.T) {
	s := newStore(t, openDB(t))
	c := login(t, s, "alice")
	at(s, 59*time.Minute)
	if got := userOf(t, s, c); got != "alice" {
		t.Errorf("after 59 minutes of 60: %v", got)
	}
	at(s, 61*time.Minute)
	if got := userOf(t, s, c); got != nil {
		t.Errorf("after 61 minutes of 60: %v's session still opens", got)
	}
}

func TestSavingStartsTheMaxAgeAgain(t *testing.T) {
	s := newStore(t, openDB(t))
	c := login(t, s, "alice")
	at(s, 50*time.Minute)
	c = login(t, s, "alice", c)
	at(s, 100*time.Minute)
	if got := userOf(t, s, c); got != "alice" {
		t.Errorf("saved 50 minutes ago: %v", got)
	}
}

// What a login needs: a cookie planted before it must not open the session after it.
func TestRenewLeavesTheOldCookieBehind(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	planted := login(t, s, "nobody")

	r, w := request(planted), httptest.NewRecorder()
	session := get(t, s, r)
	session.Values["user"] = "alice"
	if err := s.Renew(r, w, session); err != nil {
		t.Fatal(err)
	}
	if got := userOf(t, s, planted); got != nil {
		t.Errorf("the planted cookie opens %v's session", got)
	}
	if got := userOf(t, s, lastCookie(t, w)); got != "alice" {
		t.Errorf("the new cookie opens %v's session, want alice's", got)
	}
	if n := count(t, db); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
}

func TestRenewSavesANewSession(t *testing.T) {
	s := newStore(t, openDB(t))
	r, w := request(), httptest.NewRecorder()
	session := get(t, s, r)
	session.Values["user"] = "alice"
	if err := s.Renew(r, w, session); err != nil {
		t.Fatal(err)
	}
	if got := userOf(t, s, lastCookie(t, w)); got != "alice" {
		t.Errorf("user = %v", got)
	}
}

// A request still running when the person logs out must not undo it.
func TestSavingAnEndedSessionDoesntBringItBack(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	c := login(t, s, "alice")
	slow := request(c)
	session := get(t, s, slow)

	r := request(c)
	if err := s.Delete(r, httptest.NewRecorder(), get(t, s, r)); err != nil {
		t.Fatal(err)
	}
	for name, save := range map[string]func(w *httptest.ResponseRecorder) error{
		"Save":  func(w *httptest.ResponseRecorder) error { return s.Save(slow, w, session) },
		"Renew": func(w *httptest.ResponseRecorder) error { return s.Renew(slow, w, session) },
	} {
		w := httptest.NewRecorder()
		if err := save(w); !errors.Is(err, ErrGone) {
			t.Errorf("%s: err = %v, want ErrGone", name, err)
		}
		if len(w.Result().Cookies()) != 0 {
			t.Errorf("%s set a cookie", name)
		}
	}
	if n := count(t, db); n != 0 {
		t.Errorf("%d rows, want 0", n)
	}
}

func TestDeleteOutlivesTheClient(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	r := request(login(t, s, "alice"))
	session := get(t, s, r)
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	if err := s.Delete(r.WithContext(ctx), httptest.NewRecorder(), session); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db); n != 0 {
		t.Errorf("%d rows, want 0", n)
	}
}

func TestCleanupDeletesOnlyTheExpired(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	login(t, s, "alice")
	at(s, 2*time.Hour)
	bob := login(t, s, "bob")
	n, err := s.Cleanup(context.Background())
	if err != nil || n != 1 {
		t.Errorf("Cleanup = %d, %v; want 1", n, err)
	}
	if got := userOf(t, s, bob); got != "bob" || count(t, db) != 1 {
		t.Errorf("bob's session: %v, %d rows", got, count(t, db))
	}
}

func TestCleanupEveryRunsAtOnceAndStops(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	login(t, s, "alice")
	at(s, 2*time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.CleanupEvery(ctx, time.Hour, func(err error) { t.Error(err) }); close(done) }()
	for deadline := time.Now().Add(5 * time.Second); count(t, db) != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("nothing was cleaned up")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("it runs on after its context ended")
	}
}

func TestCleanupEveryReportsErrors(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var got error
	s.CleanupEvery(ctx, time.Hour, func(err error) { got = err; cancel() })
	if got == nil {
		t.Error("the database is closed and nobody heard")
	}
}

func TestTheOldLibrarysTableIsRefused(t *testing.T) {
	db := openDB(t)
	if _, err := db.Exec("CREATE TABLE sessions (id INTEGER PRIMARY KEY, session_data LONGBLOB)"); err != nil {
		t.Fatal(err)
	}
	if _, err := New(db, "sessions", time.Hour, hashKey); !errors.Is(err, ErrOldTable) {
		t.Errorf("err = %v, want ErrOldTable", err)
	}
}

func TestAStoreOpensItsOwnTableAgain(t *testing.T) {
	db := openDB(t)
	c := login(t, newStore(t, db), "alice")
	if got := userOf(t, newStore(t, db), c); got != "alice" {
		t.Errorf("after a restart: %v", got)
	}
}
