package sqlitestore

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/sessions"
	_ "modernc.org/sqlite"
)

const cookieName = "test_session"

var (
	hashKey  = []byte("0123456789abcdef0123456789abcdef")
	blockKey = []byte("fedcba9876543210fedcba9876543210")
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func newStore(t *testing.T, db *sql.DB, keys ...[]byte) *Store {
	t.Helper()
	if len(keys) == 0 {
		keys = [][]byte{hashKey, blockKey}
	}
	s, err := New(db, "sessions", time.Hour, keys...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// request is a request carrying the given cookies.
func request(cookies ...*http.Cookie) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range cookies {
		r.AddCookie(c)
	}
	return r
}

// get is the session r names.
func get(t *testing.T, s *Store, r *http.Request) *sessions.Session {
	t.Helper()
	session, err := s.Get(r, cookieName)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return session
}

// lastCookie is the session cookie a browser keeps from w: the last one set.
func lastCookie(t *testing.T, w *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	cookies := w.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("no cookie was set")
	}
	return cookies[len(cookies)-1]
}

// login saves a session for user and returns its cookie.
func login(t *testing.T, s *Store, user string, cookies ...*http.Cookie) *http.Cookie {
	t.Helper()
	r, w := request(cookies...), httptest.NewRecorder()
	session := get(t, s, r)
	session.Values["user"] = user
	if err := session.Save(r, w); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return lastCookie(t, w)
}

// userOf is the user the cookie's session names, nil without one.
func userOf(t *testing.T, s *Store, c *http.Cookie) any {
	t.Helper()
	return get(t, s, request(c)).Values["user"]
}

func count(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM sessions").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSessionRoundTrip(t *testing.T) {
	s := newStore(t, openDB(t))
	c := login(t, s, "alice")
	session := get(t, s, request(c))
	if session.IsNew || session.Values["user"] != "alice" {
		t.Errorf("IsNew = %v, user = %v; want alice's session", session.IsNew, session.Values["user"])
	}
}

func TestOnlyTheCallersValuesAreKept(t *testing.T) {
	s := newStore(t, openDB(t))
	session := get(t, s, request(login(t, s, "alice")))
	if len(session.Values) != 1 {
		t.Errorf("Values = %v, want only user", session.Values)
	}
}

func TestCookieCarriesTheStoresOptions(t *testing.T) {
	s := newStore(t, openDB(t))
	s.Options = &sessions.Options{Path: "/app", MaxAge: 600, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode}
	c := login(t, s, "alice")
	if c.Path != "/app" || c.MaxAge != 600 || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode {
		t.Errorf("cookie lost options: %s", c.Raw)
	}
}

func TestCookieIsSafeByDefault(t *testing.T) {
	c := login(t, newStore(t, openDB(t)), "alice")
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode {
		t.Errorf("want HttpOnly, Secure and SameSite=Lax: %s", c.Raw)
	}
}

func TestOneSessionsOptionsDontChangeAnothers(t *testing.T) {
	s := newStore(t, openDB(t))
	get(t, s, request()).Options.MaxAge = 1
	if c := login(t, s, "alice"); c.MaxAge != 3600 {
		t.Errorf("MaxAge = %d, want the store's 3600", c.MaxAge)
	}
}

// A row number is used again once its row is gone, and then an old cookie opens
// someone else's session.
func TestADeletedSessionsCookieNeverOpensAnother(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	old := login(t, s, "alice")
	if _, err := db.Exec("DELETE FROM sessions"); err != nil {
		t.Fatal(err)
	}
	login(t, s, "bob")
	if got := userOf(t, s, old); got != nil {
		t.Errorf("alice's old cookie opens %v's session", got)
	}
}

func TestTheDatabaseDoesntHoldTheID(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	session := get(t, s, request(login(t, s, "alice")))
	var stored string
	if err := db.QueryRow("SELECT id FROM sessions").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if session.ID == "" || stored == session.ID {
		t.Errorf("stored id %q is the session's own, %q", stored, session.ID)
	}
}

func TestSavingTwiceInARequestKeepsOneRow(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	r, w := request(), httptest.NewRecorder()
	session := get(t, s, r)
	for range 2 {
		if err := session.Save(r, w); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, db); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
}

func TestNegativeMaxAgeEndsTheSession(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	c := login(t, s, "alice")
	r, w := request(c), httptest.NewRecorder()
	session := get(t, s, r)
	session.Options.MaxAge = -1
	if err := session.Save(r, w); err != nil {
		t.Fatal(err)
	}
	if got := lastCookie(t, w); got.MaxAge >= 0 || got.Value != "" {
		t.Errorf("the browser keeps the cookie: %s", got.Raw)
	}
	if n := count(t, db); n != 0 {
		t.Errorf("%d rows left, want 0", n)
	}
}

func TestAnUnreadableCookieIsNoSession(t *testing.T) {
	db := openDB(t)
	old := login(t, newStore(t, db), "alice")
	rotated := newStore(t, db, []byte(strings.Repeat("k", 32)))
	for name, c := range map[string]*http.Cookie{"old keys": old, "garbage": {Name: cookieName, Value: "garbage"}} {
		session, err := rotated.Get(request(c), cookieName)
		if err != nil || !session.IsNew || session.ID != "" {
			t.Errorf("%s: err = %v, session = %+v; want a new session", name, err, session)
		}
	}
}

func TestADatabaseErrorIsNotALoggedOutUser(t *testing.T) {
	db := openDB(t)
	s := newStore(t, db)
	c := login(t, s, "alice")
	db.Close()
	if _, err := s.Get(request(c), cookieName); err == nil {
		t.Error("the database is closed and Get says nothing")
	}
}

func TestLargeSessionsAreSaved(t *testing.T) {
	s := newStore(t, openDB(t))
	big := strings.Repeat("x", 100_000)
	if got := userOf(t, s, login(t, s, big)); got != big {
		t.Error("a 100 kB value didn't survive")
	}
}

func TestKeysAreChecked(t *testing.T) {
	for name, keys := range map[string][][]byte{"none": nil, "empty": {{}}, "bad block key": {hashKey, []byte("short")}} {
		if _, err := New(openDB(t), "sessions", time.Hour, keys...); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestTableNameIsChecked(t *testing.T) {
	for _, name := range []string{"", "a b", "x` (id); --"} {
		// The store's own error: SQLite refuses these too, and might not the next one.
		if _, err := New(openDB(t), name, time.Hour, hashKey); err == nil || !strings.Contains(err.Error(), "can't be a table name") {
			t.Errorf("%q: err = %v, want the name refused", name, err)
		}
	}
}

func TestMaxAgeIsChecked(t *testing.T) {
	if _, err := New(openDB(t), "sessions", 0, hashKey); err == nil {
		t.Error("want an error: no session would outlive its request")
	}
}
