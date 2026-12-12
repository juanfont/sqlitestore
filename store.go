// Package sqlitestore keeps gorilla sessions in SQLite.
//
// The cookie carries a random ID, signed and, with a block key, encrypted. The table
// holds the ID's SHA-256 and the session's values, encoded with the same keys, so
// reading the database opens nobody's session.
package sqlitestore

import (
	"bytes"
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

	// ErrUndecodable comes from Get when the session is there and its values can't be
	// read: a type no longer registered with gob, or a row someone edited. The session
	// that comes with it is empty, and Delete ends it.
	ErrUndecodable = errors.New("sqlitestore: the session's values can't be decoded")

	// ErrOldTable says the table is michaeljs1990/sqlitestore's, whose IDs are row
	// numbers. Drop it or name another one: its sessions can't be kept.
	ErrOldTable = errors.New("sqlitestore: the table has row numbers as session IDs; drop it or use another name")
)

const (
	minHashKey = 32
	maxCookie  = 4096 // browsers keep no more; a longer one isn't worth decoding
	maxCookies = 16   // of one name in a request; a browser has a few at most

	cleanupBatch  = 1000
	deleteTimeout = 30 * time.Second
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
// here for programs that declare their whole schema in one place. table goes into the SQL
// as it is, and only New checks it: never take it from a request.
func Schema(table string) string {
	return fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %[1]s (
    id TEXT PRIMARY KEY,
    prev_id TEXT,
    data TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_%[1]s_expires_at ON %[1]s(expires_at);
CREATE INDEX IF NOT EXISTS idx_%[1]s_prev_id ON %[1]s(prev_id);
`, table)
}

// New returns a store over db, making its table if need be. Options start as Path=/,
// HttpOnly, Secure and SameSite=Lax, with maxAge in whole seconds: change them before
// serving, as for development over plain HTTP. keyPairs are a hash key of 32 bytes or
// more and a block key of 16, 24 or 32, then older pairs still accepted; see
// securecookie.CodecsFromPairs. Without a block key the values are signed but readable
// in the database.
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
	own := make([][]byte, len(keyPairs)) // securecookie keeps the slices it is given
	for i, k := range keyPairs {
		if i%2 == 0 && len(k) < minHashKey {
			return nil, fmt.Errorf("sqlitestore: hash key %d has %d bytes, and needs %d", i/2+1, len(k), minHashKey)
		}
		own[i] = bytes.Clone(k)
	}
	codecs := securecookie.CodecsFromPairs(own...)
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

// New reads the session the request's cookie names, the first live one if it sends
// several. Without a cookie, or with one that doesn't decode or names no live session,
// it is a new one and no error. An error is the database's, or ErrUndecodable.
func (s *Store) New(r *http.Request, name string) (*sessions.Session, error) {
	session := sessions.NewSession(s, name)
	opts := *s.Options
	session.Options = &opts
	session.IsNew = true

	for _, id := range s.cookieIDs(r, name) {
		var data string
		err := s.db.QueryRowContext(r.Context(), "SELECT data FROM "+s.table+" WHERE id = ? AND expires_at > ?", hashed(id), s.now().Unix()).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return session, fmt.Errorf("sqlitestore: reading the session: %w", err)
		}
		session.ID, session.IsNew = id, false
		values := map[any]any{}
		if err := securecookie.DecodeMulti(dataName(name, id), data, &values, s.Codecs...); err != nil {
			return session, fmt.Errorf("%w: %w", ErrUndecodable, err)
		}
		session.Values = values
		return session, nil
	}
	return session, nil
}

// cookieIDs are the IDs in the cookies called name that decode, in the browser's order.
// It may send several: one from before a change of Path or Domain, or one that a sibling
// subdomain set. Those past maxCookies aren't worth the work they ask for.
func (s *Store) cookieIDs(r *http.Request, name string) []string {
	cookies := r.CookiesNamed(name)
	var ids []string
	for _, c := range cookies[:min(len(cookies), maxCookies)] {
		var id string
		if len(c.Value) <= maxCookie && securecookie.DecodeMulti(name, c.Value, &id, s.Codecs...) == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// dataName is what a row's values are signed for: that session and no other, so values
// copied to another row don't decode.
func dataName(name, id string) string { return name + "|" + hashed(id) }

// Save writes the session and its cookie, and starts its MaxAge again. With a negative
// MaxAge it is Delete; zero is an error. It returns ErrGone, and sets no cookie, when the
// session ended or was renewed meanwhile. Of two requests that save at once, the last
// one's values stay.
func (s *Store) Save(r *http.Request, w http.ResponseWriter, session *sessions.Session) error {
	return s.save(r, w, session, session.ID)
}

// Renew is Save under a new ID; the old one opens nothing from then on, and requests
// still holding it can't save. Call it when what a session may do changes, at login above
// all: otherwise whoever planted a cookie in the browser before the login holds the
// session after it. It keeps Values: at login, clear them first.
func (s *Store) Renew(r *http.Request, w http.ResponseWriter, session *sessions.Session) error {
	return s.save(r, w, session, rand.Text())
}

// save writes the session under id, in place of its own.
func (s *Store) save(r *http.Request, w http.ResponseWriter, session *sessions.Session, id string) error {
	switch {
	case session.Options.MaxAge < 0:
		return s.Delete(r, w, session)
	case session.Options.MaxAge == 0:
		return errors.New("sqlitestore: the session's MaxAge is 0: set how long it lasts, or a negative one to delete it")
	}
	if id == "" {
		id = rand.Text()
	}
	// Both encoded before the row changes: past that, a failure would lose the session.
	data, err := securecookie.EncodeMulti(dataName(session.Name(), id), session.Values, s.Codecs...)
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
		// prev_id lets a logout that read the session before this renewal still end it.
		old := hashed(session.ID)
		res, err = s.db.ExecContext(r.Context(), "UPDATE "+s.table+
			" SET prev_id = CASE WHEN id = ?1 THEN prev_id ELSE id END, id = ?1, data = ?2, expires_at = ?3 WHERE id = ?4 AND expires_at > ?5",
			hashed(id), data, expires, old, now.Unix())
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

// Delete ends the session: its row goes, then its values, and the browser is told to
// drop the cookie. If the row can't be deleted nothing changes, and it can be tried
// again. A client that hangs up doesn't stop it; a database that doesn't answer does,
// after 30 seconds.
func (s *Store) Delete(r *http.Request, w http.ResponseWriter, session *sessions.Session) error {
	if session.ID != "" {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), deleteTimeout)
		defer cancel()
		id := hashed(session.ID)
		if _, err := s.db.ExecContext(ctx, "DELETE FROM "+s.table+" WHERE id = ? OR prev_id = ?", id, id); err != nil {
			return fmt.Errorf("sqlitestore: deleting the session: %w", err)
		}
	}
	session.ID, session.IsNew = "", true
	clear(session.Values)
	opts := *session.Options
	opts.MaxAge = -1
	http.SetCookie(w, sessions.NewCookie(session.Name(), "", &opts))
	return nil
}

// Cleanup deletes the expired sessions and says how many there were. They open nothing
// before that; this is about the size of the table. It deletes them in batches, so that
// logins and logouts get their turn to write.
func (s *Store) Cleanup(ctx context.Context) (int64, error) {
	var total int64
	for {
		res, err := s.db.ExecContext(ctx, "DELETE FROM "+s.table+" WHERE id IN (SELECT id FROM "+s.table+" WHERE expires_at <= ? LIMIT ?)", s.now().Unix(), cleanupBatch)
		if err != nil {
			return total, fmt.Errorf("sqlitestore: cleaning up: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("sqlitestore: cleaning up: %w", err)
		}
		total += n
		if n < cleanupBatch {
			return total, nil
		}
	}
}

// CleanupEvery runs Cleanup now and then every so often, until ctx ends. It blocks: give
// it a goroutine. every must be positive, as time.NewTicker's. onError hears each failure, and may be nil.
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
