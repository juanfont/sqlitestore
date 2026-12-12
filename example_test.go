package sqlitestore_test

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/juanfont/sqlitestore"
	_ "modernc.org/sqlite"
)

func Example() {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	// Keep the keys out of the code: 32 random bytes each, the same at every start.
	hashKey, blockKey := make([]byte, 32), make([]byte, 32)
	store, err := sqlitestore.New(db, "sessions", 4*time.Hour, hashKey, blockKey)
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go store.CleanupEvery(ctx, time.Hour, func(err error) { log.Print(err) })

	const name = "__Host-session"
	login := func(w http.ResponseWriter, r *http.Request) {
		session, err := store.Get(r, name)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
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
