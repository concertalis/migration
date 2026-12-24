# Migration

Versioned database migrations with checksums, locking, dry-run planning and
explicit destructive confirmation.

> **Status: v0.1.0.** The runner, the optional `command` module, the
> descriptor package and their real-database tests work today. The public
> contract is recorded in [ADR 0001](docs/adr/0001-public-contract.md). Until
> v1.0.0 a minor version may change the API; the [changelog](CHANGELOG.md)
> records every change.

## Install

The root module requires only `github.com/concertalis/persistence`:

```text
go get github.com/concertalis/migration@v0.1.0
```

The optional console commands live in a second module:

```text
go get github.com/concertalis/migration/command@v0.1.0
```

Applications bring the database driver by importing `github.com/concertalis/persistence/sqlite`
or `github.com/concertalis/persistence/postgres`. Go 1.27 or later is required.

## Modules

```text
github.com/concertalis/migration
github.com/concertalis/migration/command
```

The root module imports only the standard library and `persistence` v0.1.0. The
`command` module requires `console` v0.2.0 and the root module, and has its own
tags. Its `replace` is for local builds and has no effect on people who install it.
`internal/sqltest` is a test-only module carrying the real SQLite and PostgreSQL
drivers.

## What works today

- **Loading.** `migration.Load` reads an `fs.FS`, so `embed` works. Versions sort
  as numbers, a down file is optional, and every problem is collected in one
  `*migration.LoadError`: duplicate versions, different names, a down file
  without an up file, empty scripts, unknown directives and bad names. The
  checksum is SHA-256 of the up file with CRLF normalized to LF.
- **Planning and applying.** `Runner.Status` and `Runner.Plan` write nothing.
  `Plan` supports `Up()`, `UpTo(version)` and `Down(steps)`. `Apply` confirms
  destructive steps before running any of them, locks the database, re-reads the
  history and refuses a stale plan with `ErrPlanStale`.
- **Safety checks.** Edited or missing applied files, pending versions below an
  applied version, unfinished `running` rows and missing down files each have a
  sentinel error. `StepError` names the version, file and direction and unwraps
  to the sentinel and the driver error.
- **SQLite and PostgreSQL.** Every normal step runs inside a savepoint in one
  transaction. PostgreSQL serialises with a polled session advisory lock,
  resets session settings after each step and discards the connection so neither
  the lock nor a setting reaches the pool. SQLite serialises each step in a
  write transaction, retries lock conflicts without retrying a started script,
  and restores connection pragmas; `foreign-keys-off` compares
  `PRAGMA foreign_key_check` before and after the script.
- **Non-transactional steps.** The `no-transaction` directive saves a `running`
  row, runs one statement outside a transaction, then marks it `applied`. After
  a failure or crash a person decides with `Resolve(..., MarkApplied)` or
  `Resolve(..., MarkNotApplied)`.
- **Console commands.** `github.com/concertalis/migration/command` exposes
  `database` with `status`, `plan`, `migrate`, `rollback` and `resolve`. Results
  have stable JSON fields with no SQL text or connection string, `migrate
  --dry-run` returns the plan without applying it, destructive options require
  `--authorize`, and a `Waiter` lets an application wait for a cancelled handler
  to clean up.
- **Descriptors.** `github.com/concertalis/migration/descriptor` reads migration
  files through the same loader, never opens a database and never runs SQL. It
  emits one `migration` node per version with its source span and checksum
  evidence; the golden shape is pinned in `descriptor/testdata`.

## One short example

```go
//go:embed migrations/*.sql
var migrations embed.FS

set, err := migration.Load(migrations, "migrations")
if err != nil {
	return err
}
runner, err := migration.New(db, sqlite.Dialect(), set)
if err != nil {
	return err
}
plan, err := runner.Plan(ctx, migration.Up())
if err != nil {
	return err
}
report, err := runner.Apply(ctx, plan)
if err != nil {
	return err
}
```

The [guide](docs/guide.md) covers directives, confirmation, backups before a
destructive step, expand-and-contract changes, the console commands and both
backends. Runnable examples live in `example_test.go` and
`internal/sqltest/example_test.go`.

## What it does not do

- No migrations written in Go, no database other than SQLite and PostgreSQL, no
  SQL generation from structs and no automatic migration on application start.
- No new commands in the `concertalis` CLI, no logging, metrics or telemetry.
- The destructive check is a keyword search, not a proof of safety. An `UPDATE`,
  trigger or function call can also destroy data; take a backup and use
  expand-and-contract changes.

## Verify

Run `xdrun ci` for formatting, vet, lint, tests, build, security and the docs
build across all modules. Run `xdrun test:postgres` to run the PostgreSQL tests
against a temporary `postgres:18-alpine` container bound to `127.0.0.1`. The
SQLite and PostgreSQL tests live in `internal/sqltest`; the root and `command`
module tests never require a database.

## Place in the ecosystem

| | |
|---|---|
| Layer | data |
| Umbrella milestone | M4 |
| Ecosystem dependencies | `persistence` |
| Optional modules | `command` (`console`) |
| Used by | none |

Every Concertalis component works without the framework distribution, an LLM,
MCP, a network connection or telemetry.

## License

BSD-3-Clause. See [LICENSE](LICENSE).

---

Part of the Concertalis ecosystem. A Phillarmonic Software project.
