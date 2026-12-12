# sqlitestore

A [gorilla/sessions](https://github.com/gorilla/sessions) store that keeps sessions in SQLite.

```shell
go get github.com/juanfont/sqlitestore
```

It takes any `*sql.DB` and brings no driver: use [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite),
[mattn/go-sqlite3](https://github.com/mattn/go-sqlite3) or another.

```go
store, err := sqlitestore.New(db, "sessions", 4*time.Hour, hashKey, blockKey)
if err != nil {
    return err
}
go store.CleanupEvery(ctx, time.Hour, func(err error) { log.Print(err) })

session, err := store.Get(r, "__Host-session")
session.Values["user"] = user.ID
err = store.Renew(r, w, session) // at login
err = session.Save(r, w)         // any other change
err = store.Delete(r, w, session) // at logout
```

`hashKey` signs and `blockKey` encrypts: 32 random bytes each, kept out of the code. To change them,
pass the new pair first and the old one after it until the old sessions have expired.

## What it does

- **IDs are random**, at least 128 bits, and the table holds only their SHA-256. Someone who reads the
  database can't open a session with what they find.
- **`Renew` changes the ID.** Call it at login, and wherever else a session gains rights. With `Save`
  alone, a cookie planted in the browser before the login opens the session after it.
- **`Delete` ends the session in the database**, not only in the browser. A request still running can't
  bring it back: its `Save` returns `ErrGone`.
- **Cookies are `HttpOnly`, `Secure` and `SameSite=Lax`** unless `store.Options` says otherwise. For
  development over plain HTTP set `store.Options.Secure = false`.
- **A cookie that doesn't decode is no session**, as after a change of keys, and not an error. Errors
  from `Get` are the database's.

## What to know

- A session lasts `MaxAge` from its last `Save` or `Renew`. There is no limit on its whole life: if you
  want one, keep the login time in `Values` and check it.
- `SameSite=Lax` doesn't stop requests from sibling subdomains. Check the origin of writes too, with
  [`http.CrossOriginProtection`](https://pkg.go.dev/net/http#CrossOriginProtection).
- A cookie name that starts with `__Host-` keeps sibling subdomains from setting the cookie. It needs
  `Secure`, `Path=/` and no `Domain`, which are the defaults.
- Values are encoded with `encoding/gob`: register your own types with `gob.Register`.
- `Schema(table)` is the SQL the store runs, for tools that compare a database with a declared schema.

## Coming from michaeljs1990/sqlitestore

That library is archived, and this is a rewrite of it with another API and another table. `New` refuses
its table with `ErrOldTable`: use a new name, or drop the old one. Everyone logs in again once.

## License

MIT. See [LICENSE](LICENSE).
