# Migration

Versioned database migrations with checksums, locking, dry-run planning and
explicit destructive confirmation.

> **Status: v0.1.0.** The runner works on SQLite and PostgreSQL, with an
> optional `command` module for `console` applications and a file-only
> `descriptor` package. The public contract is in
> [ADR 0001](adr/0001-public-contract.md). Until v1.0.0 a minor version may
> change the API; the
> [changelog](https://github.com/concertalis/migration/blob/master/CHANGELOG.md)
> records every change.

Migration is a Go library that applies numbered SQL files, records their
checksums in a history table in the same database, refuses edited or missing
files, and never runs a destructive step without explicit confirmation. The
root module requires only `persistence`; the application brings the SQLite or
PostgreSQL driver.

## Modules

```text
github.com/concertalis/migration
github.com/concertalis/migration/command
```

Requires Go 1.27 or later.

## What works

`migration.Load` validates an `fs.FS` directory and normalizes CRLF before
hashing. `Runner.Status` and `Runner.Plan` write nothing; `Runner.Apply` locks,
re-checks history and refuses a stale plan; `Runner.Resolve` settles a
non-transactional `running` row. PostgreSQL uses a polled session advisory lock
and discards its connection after every use; SQLite serialises each step in a
write transaction and restores connection pragmas. The [guide](guide.md) covers
the directives, backups before destructive steps, expand-and-contract changes,
both backends and the console commands.

The [glossary](glossary.md) defines the terms used by the project.
