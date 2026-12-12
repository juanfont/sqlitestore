# AGENTS.md

Guidance for AI coding agents working in **sqlitestore** (`github.com/juanfont/sqlitestore`), a
gorilla/sessions store on SQLite. Read [README.md](README.md) for what it promises. Applications trust
it with their logins: a mistake here is an account takeover there.

## Rules that don't bend

All but 10 have a test or a CI check. If a change makes one fail, the change is wrong, not the test.

1. **Session IDs are random and never come back.** They come from `crypto/rand`. No row numbers, no
   counters, no IDs from the request.
2. **The table never holds an ID**, only its hash (`hashed`).
3. **Every cookie carries the store's options.** `New` copies `Options` whole, so one session's change
   doesn't reach another.
4. **An ended session stays ended.** `Save` and `Renew` update a row that exists or return `ErrGone`.
   Never turn that into an upsert. On an error no cookie is set or dropped and the session keeps its ID,
   so the caller can try again.
5. **`Renew` is one statement.** The old ID stops working in the same write that makes the new one work.
   It stays in `prev_id` only so a logout already running can end the session. It never opens one.
6. **A database error is an error**, never "no session". A cookie that doesn't decode is "no session",
   never an error.
7. **Expiry is the database's**, checked on every read. Cleanup only frees space.
8. **Values are signed for their row** (`dataName`), so they don't open from another.
9. **SQL takes values through `?`.** The table name is the one thing put into the text, and `New` checks
   it against `tableName`.
10. **Nothing is logged.** Errors go back to the caller, without IDs, cookies or values in them.
11. **No SQLite driver outside the tests.** The caller brings one.

## Conventions

- **Test first.** Write the test, watch it fail for the right reason, then the code. Tests use a real
  SQLite file, no mocks. `at` moves the store's clock.
- **Small.** One source file, two direct dependencies. A new dependency or option needs a strong reason.
- **The schema is an interface.** Programs compare `Schema` with their own copy, so any change to it is
  a breaking release.
- **Comments** say why, not what.
- **Actions are pinned by commit**, with the version in a comment. Dependabot moves them.
- **This repository is public.** Never name a private project, host or user of the library in code,
  issues, commits or docs.

## Commands

```bash
go test ./...
go test -race -count=3 ./...
go test -run='^$' -fuzz=FuzzCookie -fuzztime=30s .
go vet ./... && gofmt -l . && go mod tidy -diff
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run github.com/securego/gosec/v2/cmd/gosec@v2.30.0 -quiet ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 -test ./...
```

## Releasing

Wait for CI to pass on `main`, then push a `vX.Y.Z` tag there. The Go proxy can serve a tag the moment it
is pushed, so `release.yml`, which runs CI again and writes the GitHub release, can't hold back a bad one.
Never move a tag: release the next.
