package sqlitestore_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/juanfont/sqlitestore"
	_ "modernc.org/sqlite"
)

// secret stands in for reading 32 random bytes from your configuration. They must be the
// same at every start, or every restart logs everyone out.
func secret(string) []byte {
	key := make([]byte, 32)
	rand.Read(key)
	return key
}

func Example() {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	store, err := sqlitestore.New(db, "sessions", 4*time.Hour, secret("hash key"), secret("block key"))
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go store.CleanupEvery(ctx, time.Hour, func(err error) { log.Print(err) })

	const name = "__Host-session"
	login := func(w http.ResponseWriter, r *http.Request) {
		session, err := store.Get(r, name)
		// Values that can't be read don't stop a login: Renew replaces them.
		if err != nil && !errors.Is(err, sqlitestore.ErrUndecodable) {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		clear(session.Values) // nothing from before the login
		session.Values["user"] = "alice"
		// Renew, not Save: the session is worth more from here on.
		if err := store.Renew(r, w, session); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	}

	w := httptest.NewRecorder()
	login(w, httptest.NewRequest(http.MethodPost, "/login", nil))
	c := w.Result().Cookies()[0]
	fmt.Println(c.Name, c.HttpOnly, c.Secure, c.SameSite == http.SameSiteLaxMode)
	// Output: __Host-session true true true
}
