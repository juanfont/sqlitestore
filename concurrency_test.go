package sqlitestore

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Two tabs finishing a login at once: one ID wins, and the other is told.
func TestOneRenewalWins(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	c := login(t, s, "alice")

	const tabs = 8
	type result struct {
		w   *httptest.ResponseRecorder
		err error
	}
	results := make([]result, tabs)
	var ready, wg sync.WaitGroup
	ready.Add(tabs)
	for i := range tabs {
		wg.Go(func() {
			r := request(c)
			session, err := s.Get(r, cookieName)
			ready.Done()
			ready.Wait() // every tab has read the session before any renews it
			if err == nil {
				results[i].w = httptest.NewRecorder()
				err = s.Renew(r, results[i].w, session)
			}
			results[i].err = err
		})
	}
	wg.Wait()

	won := 0
	for _, res := range results {
		switch {
		case res.err == nil:
			won++
			if got := userOf(t, s, lastCookie(t, res.w)); got != "alice" {
				t.Errorf("the winner's cookie opens %v's session", got)
			}
		case !errors.Is(res.err, ErrGone):
			t.Errorf("err = %v, want ErrGone", res.err)
		}
	}
	if won != 1 || count(t, db) != 1 {
		t.Errorf("%d renewals won and %d rows are left, want 1 and 1", won, count(t, db))
	}
	if got := userOf(t, s, c); got != nil {
		t.Errorf("the cookie from before opens %v's session", got)
	}
}

func FuzzCookie(f *testing.F) {
	f.Add("")
	f.Add("garbage")
	f.Add("MTc5NzA3NDc3Nnw1VjltNkNDakg0UTY3dUlSWmU4TjJ2STdpTDRpfCJpSieEaS5paoIE2QFc-VrhA6zvPqsVFt9q6f5GX3bd")
	db, err := sql.Open("sqlite", filepath.Join(f.TempDir(), "sessions.db"))
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	s, err := New(db, "sessions", time.Hour, hashKey, blockKey)
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, value string) {
		session, err := s.Get(request(&http.Cookie{Name: cookieName, Value: value}), cookieName)
		if err != nil || !session.IsNew || len(session.Values) != 0 {
			t.Errorf("%q: err = %v, IsNew = %v, Values = %v", value, err, session.IsNew, session.Values)
		}
	})
}

// Logout against renewal, both having read the session: however they interleave, the
// session is over.
func TestLogoutBeatsRenewal(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	for range 100 {
		c := login(t, s, "alice")
		logout, stepUp := request(c), request(c)
		ending, renewing := get(t, s, logout), get(t, s, stepUp)
		var wg sync.WaitGroup
		wg.Go(func() {
			if err := s.Delete(logout, httptest.NewRecorder(), ending); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := s.Renew(stepUp, httptest.NewRecorder(), renewing); err != nil && !errors.Is(err, ErrGone) {
				t.Error(err)
			}
		})
		wg.Wait()
		if n := count(t, db); n != 0 {
			t.Fatalf("logged out, and %d rows are left", n)
		}
	}
}
