# sqlitestore

A [gorilla/sessions](https://github.com/gorilla/sessions) store that keeps sessions in SQLite.

```shell
go get github.com/juanfont/sqlitestore
```

It takes any `*sql.DB` and brings no driver: use [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite),
[mattn/go-sqlite3](https://github.com/mattn/go-sqlite3) or another.

```go
// One writer at a time, and the others wait instead of failing.
db, err := sql.Open("sqlite", "file:app.db?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)")

store, err := sqlitestore.New(db, "sessions", 4*time.Hour, hashKey, blockKey)
if err != nil {
    return err
}
go store.CleanupEvery(ctx, time.Hour, func(err error) { log.Print(err) })

session, err := store.Get(r, "__Host-session")
clear(session.Values)            // at login: nothing from before it
session.Values["user"] = user.ID
err = store.Renew(r, w, session)
err = session.Save(r, w)         // any other change
err = store.Delete(r, w, session) // at logout
```

Set a busy timeout, with your driver's syntax, or `db.SetMaxOpenConns(1)`. Without either, SQLite
refuses writes that overlap, and logins and logouts fail under load.

`hashKey` signs and `blockKey` encrypts: 32 random bytes each, kept out of the code. To change them,
pass the new pair first and the old one after it until the old sessions have expired. Keys go in pairs:
without block keys, put `nil` in their place (`newHash, nil, oldHash, nil`), or the old hash key is taken
for the new one's block key and everyone is logged out.

## What it does

- **IDs are random**, at least 128 bits, and the table holds only their SHA-256. Someone who reads the
  database can't open a session with what they find.
- **`Renew` changes the ID.** Call it at login, and wherever else a session gains or loses rights. With
  `Save` alone, a cookie planted in the browser before the login opens the session after it.
- **`Delete` ends the session in the database**, not only in the browser. A request still running can't
  bring it back: its `Save` returns `ErrGone`. If the database refuses, the cookie stays and `Delete`
  can be tried again.
- **Values are signed for their session**: copied to another row, they don't open.
- **Cookies are `HttpOnly`, `Secure` and `SameSite=Lax`** unless `store.Options` says otherwise. For
  development over plain HTTP set `store.Options.Secure = false` and use a name without `__Host-`,
  which browsers refuse without `Secure`.
- **A cookie that doesn't decode is no session**, as after a change of keys, and not an error. Errors
  from `Get` are the database's, or `ErrUndecodable`.

## What to know

- `ErrUndecodable` means the session's values can't be read, as when a release stops registering a type
  with `gob`. Answer it with `Delete` and a new login, or its user is locked out until it expires. The
  login itself can go on with the empty session that comes with it: `Renew` replaces the old one.
- When two requests save one session at once, the last one wins, and can bring back a value the other
  removed. `Renew` prevents that: the late `Save` gets `ErrGone`. So log out with `Delete`, not by
  removing the user and saving.
- A request sent with the cookie from before a `Renew`, and read after it, finds no session. If it saves
  one, that new cookie replaces the renewed one and the person is logged out. So don't save new sessions
  in requests that run beside others, such as a page's background ones.
- `Delete` also ends a session renewed once since the request read it. It can't find one renewed twice
  meanwhile, or renewed before the request came, as by someone with a stolen cookie. The number on the
  account, below, ends those too.
- A session lasts `MaxAge` from its last `Save` or `Renew`. There is no limit on its whole life: if you
  want one, keep the login time in `Values` and check it.
- `SameSite=Lax` doesn't stop requests from sibling subdomains. Check the origin of writes too, with
  [`http.CrossOriginProtection`](https://pkg.go.dev/net/http#CrossOriginProtection).
- **Use a cookie name that starts with `__Host-`.** It keeps sibling subdomains from setting the cookie,
  and `Renew` doesn't replace it: a planted cookie can put a person in someone else's session. It needs
  `Secure`, `Path=/` and no `Domain`, which are the defaults.
- Someone who can write to the database can still make a session last longer or bring back an old row.
- Deleted values can stay in the file until SQLite writes over them, and in its WAL and your backups.
  Without a block key they are readable there: use one, and keep the files readable by your program alone.
  `PRAGMA secure_delete` makes SQLite overwrite them in the database file.
- Every first `Save` adds a row. Rate limit the anonymous requests that save, such as the start of a login.
- To end all of a person's sessions, keep a number on their account, put it in `Values` at login, and
  refuse sessions with an older one.
- If you replace `store.Options`, set `MaxAge`: saving with 0 is an error.
- Use one cookie name per store: gorilla keeps a request's sessions by name.
- Values are encoded with `encoding/gob`: register your own types with `gob.Register`.
- `Schema(table)` is the SQL the store runs, for tools that compare a database with a declared schema.
  It doesn't check the name, as `New` does: never take it from a request.

## Coming from michaeljs1990/sqlitestore

That library is archived, and this is a rewrite of it with another API and another table. `New` refuses
its table with `ErrOldTable`: use a new name, or drop the old one. Everyone logs in again once.

## License

MIT. See [LICENSE](LICENSE).
