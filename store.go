// Package sqlitestore keeps gorilla sessions in SQLite.
//
// The cookie carries a random ID, signed and, with a block key, encrypted. The table
// holds the ID's SHA-256 and the session's values, encoded with the same keys, so
// reading the database opens nobody's session.
package sqlitestore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/gorilla/securecookie"
	"github.com/gorilla/sessions"
)

var (
	// ErrGone is the answer to saving a session whose row is no longer there: another
	// request deleted or renewed it meanwhile. Saving it again would bring back a
	// session someone ended.
	ErrGone = errors.New("sqlitestore: the session no longer exists")

	// ErrOldTable says the table is michaeljs1990/sqlitestore's, whose IDs are row
	// numbers. Drop it or name another one: its sessions can't be kept.
	ErrOldTable = errors.New("sqlitestore: the table has row numbers as session IDs; drop it or use another name")
)

// DB is what the store needs: *sql.DB, or anything that wraps one. Bring any SQLite
// driver.
type DB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Store is a sessions.Store.
type Store struct {
	// Codecs sign and encrypt the cookie's ID and the stored values.
	Codecs []securecookie.Codec
	// Options are every new session's cookie options. MaxAge is also how long the
	// session lasts in the database, counted from its last Save.
	Options *sessions.Options

	db    DB
	table string
	now   func() time.Time
}

var _ sessions.Store = (*Store)(nil)

var tableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Schema is the SQL that makes the table and its index. The store runs it itself; it is
// here for programs that declare their whole schema in one place.
func Schema(table string) string {
	return fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %[1]s (
    id TEXT PRIMARY KEY,
    data TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_%[1]s_expires_at ON %[1]s(expires_at);
`, table)
}

// New returns a store over db, making its table if need be. Options start as Path=/,
// HttpOnly, Secure and SameSite=Lax, with maxAge in whole seconds: change them before
// serving, as for development over plain HTTP. keyPairs are a hash key and a block key,
// then older pairs still accepted; see securecookie.CodecsFromPairs.
func New(db DB, table string, maxAge time.Duration, keyPairs ...[]byte) (*Store, error) {
	if !tableName.MatchString(table) {
		return nil, fmt.Errorf("sqlitestore: %q can't be a table name", table)
	}
	if maxAge < time.Second {
		return nil, errors.New("sqlitestore: maxAge must be a second or more")
	}
	codecs, err := newCodecs(keyPairs)
	if err != nil {
		return nil, err
	}

	ctx := context.Background()
	var idType string
	err = db.QueryRowContext(ctx, "SELECT upper(type) FROM pragma_table_info(?) WHERE name = 'id'", table).Scan(&idType)
	switch {
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("sqlitestore: reading the table: %w", err)
	case err == nil && idType != "TEXT":
		return nil, fmt.Errorf("%w: %s", ErrOldTable, table)
	}
	if _, err := db.ExecContext(ctx, Schema(table)); err != nil {
		return nil, fmt.Errorf("sqlitestore: creating the table: %w", err)
	}

	return &Store{
		Codecs:  codecs,
		Options: &sessions.Options{Path: "/", MaxAge: int(maxAge / time.Second), HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode},
		db:      db,
		table:   table,
		now:     time.Now,
	}, nil
}

// newCodecs checks the keys by using them: securecookie reports a bad one only when it
// encodes.
func newCodecs(keyPairs [][]byte) ([]securecookie.Codec, error) {
	if len(keyPairs) == 0 {
		return nil, errors.New("sqlitestore: a hash key is needed")
	}
	codecs := securecookie.CodecsFromPairs(keyPairs...)
	for i, c := range codecs {
		if sc, ok := c.(*securecookie.SecureCookie); ok {
			// expires_at alone says when a session ends, and values live in the
			// database, where a cookie's 4 kB don't apply.
			sc.MaxAge(0)
			sc.MaxLength(0)
		}
		if _, err := c.Encode("check", "check"); err != nil {
			return nil, fmt.Errorf("sqlitestore: key pair %d: %w", i+1, err)
		}
	}
	return codecs, nil
}

// Get is the request's session called name, read once per request.
func (s *Store) Get(r *http.Request, name string) (*sessions.Session, error) {
	return sessions.GetRegistry(r).Get(s, name)
}

// New reads the session the request's cookie names. Without a cookie, or with one that
// doesn't decode or names no live session, it is a new one and no error. An error is the
// database's.
func (s *Store) New(r *http.Request, name string) (*sessions.Session, error) {
	session := sessions.NewSession(s, name)
	opts := *s.Options
	session.Options = &opts
	session.IsNew = true

	c, err := r.Cookie(name)
	if err != nil {
		return session, nil
	}
	var id string
	if securecookie.DecodeMulti(name, c.Value, &id, s.Codecs...) != nil {
		return session, nil
	}
	var data string
	err = s.db.QueryRowContext(r.Context(), "SELECT data FROM "+s.table+" WHERE id = ? AND expires_at > ?", hashed(id), s.now().Unix()).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return session, nil
	}
	if err != nil {
		return session, fmt.Errorf("sqlitestore: reading the session: %w", err)
	}
	values := map[any]any{}
	if err := securecookie.DecodeMulti(name, data, &values, s.Codecs...); err != nil {
		return session, fmt.Errorf("sqlitestore: decoding the session: %w", err)
	}
	session.ID, session.Values, session.IsNew = id, values, false
	return session, nil
}

// Save writes the session and its cookie, and starts its MaxAge again. With a MaxAge of
// zero or less it deletes both. It returns ErrGone, and sets no cookie, when the session
// was ended meanwhile.
func (s *Store) Save(r *http.Request, w http.ResponseWriter, session *sessions.Session) error {
	return s.save(r, w, session, session.ID)
}

// Renew is Save under a new ID; the old one opens nothing from then on. Call it when
// what a session may do grows, at login above all: otherwise whoever planted a cookie in
// the browser before the login holds the session after it.
func (s *Store) Renew(r *http.Request, w http.ResponseWriter, session *sessions.Session) error {
	return s.save(r, w, session, rand.Text())
}

// save writes the session under id, in place of its own.
func (s *Store) save(r *http.Request, w http.ResponseWriter, session *sessions.Session, id string) error {
	if session.Options.MaxAge <= 0 {
		return s.Delete(r, w, session)
	}
	if id == "" {
		id = rand.Text()
	}
	// Both encoded before the row changes: past that, a failure would lose the session.
	data, err := securecookie.EncodeMulti(session.Name(), session.Values, s.Codecs...)
	if err != nil {
		return fmt.Errorf("sqlitestore: encoding the session: %w", err)
	}
	cookie, err := securecookie.EncodeMulti(session.Name(), id, s.Codecs...)
	if err != nil {
		return fmt.Errorf("sqlitestore: encoding the cookie: %w", err)
	}

	now := s.now()
	expires := now.Add(time.Duration(session.Options.MaxAge) * time.Second).Unix()
	var res sql.Result
	if session.ID == "" {
		res, err = s.db.ExecContext(r.Context(), "INSERT INTO "+s.table+" (id, data, created_at, expires_at) VALUES (?, ?, ?, ?)",
			hashed(id), data, now.Unix(), expires)
	} else {
		res, err = s.db.ExecContext(r.Context(), "UPDATE "+s.table+" SET id = ?, data = ?, expires_at = ? WHERE id = ?",
			hashed(id), data, expires, hashed(session.ID))
	}
	if err != nil {
		return fmt.Errorf("sqlitestore: saving the session: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlitestore: saving the session: %w", err)
	}
	if n == 0 {
		return ErrGone
	}
	session.ID = id
	http.SetCookie(w, sessions.NewCookie(session.Name(), cookie, session.Options))
	return nil
}

// Delete ends the session: its row goes, its values too, and the browser is told to drop
// the cookie. A client that hangs up doesn't stop it.
func (s *Store) Delete(r *http.Request, w http.ResponseWriter, session *sessions.Session) error {
	opts := *session.Options
	opts.MaxAge = -1
	http.SetCookie(w, sessions.NewCookie(session.Name(), "", &opts))
	clear(session.Values)
	id := session.ID
	session.ID, session.IsNew = "", true
	if id == "" {
		return nil
	}
	if _, err := s.db.ExecContext(context.WithoutCancel(r.Context()), "DELETE FROM "+s.table+" WHERE id = ?", hashed(id)); err != nil {
		return fmt.Errorf("sqlitestore: deleting the session: %w", err)
	}
	return nil
}

// Cleanup deletes the expired sessions and says how many there were. They open nothing
// before that; this is about the size of the table.
func (s *Store) Cleanup(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM "+s.table+" WHERE expires_at <= ?", s.now().Unix())
	if err != nil {
		return 0, fmt.Errorf("sqlitestore: cleaning up: %w", err)
	}
	return res.RowsAffected()
}

// CleanupEvery runs Cleanup now and then every so often, until ctx ends. It blocks: give
// it a goroutine. onError hears each failure, and may be nil.
func (s *Store) CleanupEvery(ctx context.Context, every time.Duration, onError func(error)) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if _, err := s.Cleanup(ctx); err != nil && ctx.Err() == nil && onError != nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// hashed is an ID as the table keeps it. The ID is 128 random bits or more, so a plain
// hash can't be guessed back.
func hashed(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}
