# Guide

This guide covers migration files, planning, applying, destructive changes,
both database backends and the optional console commands. The full public
contract is in [ADR 0001](adr/0001-public-contract.md).

## Migration files

Migrations live in one directory in an `fs.FS`, so `embed` works:

```text
migrations/
  0001_create_users.up.sql
  0001_create_users.down.sql
  0002_add_email.up.sql
```

The file name is `<version>_<name>.up.sql` with an optional matching `.down.sql`.
The version is a positive integer, so `2` sorts before `10` and timestamp
versions fit; the name uses lowercase letters, digits and underscores. A down
file without an up file, two files for the same version and direction, a
different name for the same version, an empty script and any other `.sql` name
are load errors. Every problem is returned together in `*migration.LoadError`.

Directives are `--` comment lines at the top of a file, before the first
statement; blank lines and ordinary line or block comments may come before or
between them. A directive below the first statement, one with wrong capitals
or spacing, and an unknown directive are load errors with the file and line.
Text inside a quoted string or a PostgreSQL dollar-quoted body is not treated
as a directive. A block comment ends at the first `*/`, as SQLite does; a `/*`
inside a block comment and a block comment that never ends are load errors with
their line.

| Directive | Meaning |
|---|---|
| `-- migration: destructive` | Needs confirmation before `Apply` |
| `-- migration: no-transaction` | Runs outside a transaction; exactly one statement, never a transaction control command |
| `-- migration: foreign-keys-off` | SQLite only: foreign keys off during this step |

A leading UTF-8 byte order mark is removed before parsing, SQL generation and
checksumming. The checksum is SHA-256 of the up file with CRLF normalized to
LF, so a Windows checkout does not look edited and a BOM makes no difference.

## Loading, planning and applying

```go
set, err := migration.Load(files, "migrations")        // no database
runner, err := migration.New(db, sqlite.Dialect(), set) // no database call

status, err := runner.Status(ctx)                       // reads only
plan, err := runner.Plan(ctx, migration.Up())           // reads only; also UpTo(v), Down(n)
report, err := runner.Apply(ctx, plan)                  // destructive plans need AllowDestructive()
err = runner.Resolve(ctx, version, migration.MarkApplied) // or MarkNotApplied
```

`Status` and `Plan` look up the history table in the catalog and treat a missing
table as empty; they write nothing. The first `Apply` creates the table named
`concertalis_migrations`. Change the table with `migration.WithTable(name)`
(lowercase letters, digits and underscores, starting with a letter, up to 63
characters) and bound lock waits with `migration.WithLockTimeout(d)`; the
default timeout is one minute.

`Apply` takes the plan the person saw. Under the lock it re-reads history and
returns `ErrPlanStale` without changing anything if the plan no longer fits.
If somebody else already finished the whole `Up` plan, `Apply` succeeds without
doing anything. A multi-step `Down(n)` plan can roll back some of its steps;
each remaining step is checked against the current highest applied versions.
Every step error names the version, file and direction in a `*migration.StepError`
and keeps `errors.Is` and `errors.As` working through the sentinel and driver
errors. A cancelled step reports the context error and its cause once for any
cause error type, including one Go cannot compare, without panicking. The
library itself adds no SQL text, query arguments or connection
strings to its errors, though a driver's message can quote part of a failing
statement. The sentinels are `ErrEdited`, `ErrMissing`, `ErrOutOfOrder`,
`ErrPlanStale`, `ErrUnfinished`, `ErrNotConfirmed`, `ErrNoDown`, `ErrLockTimeout`,
`ErrNotRunning`, `ErrUnsupportedDB` and `ErrForeignKeysOff`.

A normal step runs the script and its history row in one transaction, with the
script inside `Tx.Savepoint` so a `COMMIT` in the script is detected. When a
normal script fails, the error says the step was undone if the savepoint rolled
back cleanly, and warns that part of the script may already be saved only when
the savepoint could not be rolled back or released (for example after
`COMMIT`). Going down removes its history row in that transaction. A `no-transaction` step first saves
a `running` row, runs its single statement, then marks it `applied` with a
short context of its own even if the step context ends just after the statement
succeeds. Its one statement cannot be a transaction control command (`BEGIN`,
`START TRANSACTION`, `COMMIT`, `END`, `ROLLBACK`, `ABORT`, `SAVEPOINT`,
`RELEASE` or `PREPARE TRANSACTION`); loading refuses those even after leading
empty statements (stray semicolons and comments). After a failure or
crash the row stays `running` and blocks everything except `Status` and
`Resolve`. That `ErrUnfinished` error says the step may still be running in
another process and that a person must check before using `Resolve`; on
PostgreSQL `Resolve` takes the same advisory lock and waits for the running
process, while on SQLite the runner cannot know whether the other process is
still alive. The finishing write is guarded by `state = 'running'`, so if a
`Resolve` changed the row in between, `Apply` returns an error saying the
history row is no longer running instead of reporting success.

## Destructive steps, backups and expand-and-contract

A step is destructive when it rolls back, carries the `destructive` directive, or
contains the word `DROP`, `TRUNCATE` or `DELETE` as a whole word anywhere,
including comments; parts of longer names like `deleted_at` or `dropdown` do
not count. A false alarm costs one confirmation; `Apply` refuses the whole plan before running
any step unless `migration.AllowDestructive()` is passed. The plan names each
destructive step and its reason.

That keyword search is not proof of safety. An `UPDATE`, a trigger or a function
call can also destroy data, and SQLite rebuilding a parent table with foreign
keys on can delete child rows without an error unless the step uses
`foreign-keys-off`. **Take a backup before every destructive step and test that
the backup restores:**

```bash
pg_dump --format=custom --file=backup-before-0007.dump "$DATABASE_URL"
sqlite3 app.db ".backup 'backup-before-0007.db'"
```

Prefer never dropping a column in the same deployment that stops using it.
Expand and contract instead:

1. **Expand:** add the new column or table in a migration. Keep it nullable or
   give it a default, and keep the old column working.
2. **Deploy:** release application code that writes both the old and new shapes
   and reads either one.
3. **Backfill:** fill the new column from the old data in a migration or a
   backfill job, in batches when the table is large.
4. **Contract:** only after no deployed code references the old column, add a
   later migration that drops it. That step needs confirmation and a backup.

On SQLite, `foreign-keys-off` turns foreign keys off on the connection before the
transaction, compares `PRAGMA foreign_key_check` with the check from before the
script and rolls back on any new broken reference; an already broken row,
including in a `WITHOUT ROWID` table, stays part of the baseline. The pragma is restored
afterwards and the connection is kept, because discarding a connection to an
in-memory database would delete it; a failure to restore `foreign_keys` returns
an error, discards that connection and still lists the finished step in the
report. On PostgreSQL the directive is an error.
A `no-transaction` step cannot roll back; for example `CREATE INDEX CONCURRENTLY`
leaves its `running` row behind on failure so a person can check the index and
call `Resolve`.

## Backends and locking

Migration needs `github.com/concertalis/persistence`, and the application picks
the driver module:

- **SQLite:** each step is one write transaction whose first statement is a
  write, and it re-reads history inside the transaction. Lock conflicts retry
  until the lock timeout, never after the script has started. `foreign_keys` and
  `busy_timeout` are restored on the same connection; any other `PRAGMA` in a
  SQLite script stays on the pooled connection.
- **PostgreSQL:** one connection holds a session advisory lock taken by polling
  `pg_try_advisory_lock`, derived from the schema and table name. The role and
  session authorization are reset before a normal step writes its history row
  and after a no-transaction statement; after each completed step `RESET ROLE`,
  `RESET SESSION AUTHORIZATION` and `RESET ALL` run. A failed reset stops before
  the next step and still reports the step that finished. A failed step does not
  run a reset because the connection is discarded, so cancelling does not add a
  reset error; the context error and its cause appear once while `errors.Is`
  still reaches them and the driver error. The connection is thrown
  away at the end, including after cancellation or a panic, so neither the lock
  nor a session setting reaches the pool. `RESET ALL`, `RESET ROLE` and `RESET
  SESSION AUTHORIZATION` go back to the settings from the start of the
  connection, so a setting the application makes with its own `SET` after
  connecting is lost after the first step; put such settings in the connection
  string. `Resolve` takes the same advisory lock and waits for a running `Apply`
  to finish. PostgreSQL needs a direct connection or a session-mode pooler;
  transaction-mode poolers cannot keep a session lock.

Both backends are tested against their real databases in `internal/sqltest`.
Run `xdrun test:postgres` to start a temporary PostgreSQL container; `xdrun ci`
runs the rest of the gate and builds this site.

## Console commands

The optional `github.com/concertalis/migration/command` module adds a `database`
command tree for applications that use `console`:

```go
open := func(ctx context.Context, opts ...migration.Option) (*migration.Runner, error) {
	return migration.New(db, sqlite.Dialect(), set, opts...)
}
root, waiter := command.Database(open, command.WithTable("concertalis_migrations"))
result := console.Run(ctx, root, os.Args[1:], console.RunOptions{
	Mode:   console.Machine,
	Format: console.FormatJSON,
	Stdout: os.Stdout,
	Stderr: os.Stderr,
})
// console.Run returns on cancellation without waiting for the handler.
// Wait for the running migration to stop and clean up before exiting.
waiter.Wait()
os.Exit(int(result.ExitCode))
```

The subcommands are `status`, `plan`, `migrate`, `rollback` and `resolve`.
`plan` and `migrate` accept `--allow-out-of-order`; `migrate --dry-run` and
`rollback --dry-run` return the same plan data as `plan` without applying
anything, and `rollback --dry-run` needs no authorization. `migrate` shows the
plan it ran and the completed steps; if `Apply` reports a stale plan, `migrate`
plans again and continues, while a destructive step still needs
`--allow-destructive` (and `--authorize`) on the replanned plan. When
`migrate` or `rollback` fails after some steps, the error message lists the
completed versions. `rollback` takes an optional number of steps (default
`1`). `resolve` takes a version and `applied` or `not-applied`.
`--allow-destructive` is a destructive option, so it also needs `--authorize`
and is refused before the opener runs when authorization is missing. Results
have stable JSON fields and never contain SQL text or a connection string. The
opener is called only when a handler actually runs.

`Waiter.Wait` waits for running handlers and closes the waiter: a handler that
had not registered before `Wait` returned does not open the runner or start
work.

## Descriptors

`github.com/concertalis/migration/descriptor` exports the files as an
intelligence graph document with node kind `migration`, one node per version in
numeric order, a source span at line 1 of the up file, `schema_version` and the
normalized checksum as evidence. It reads files through `migration.Load`, never
opens a database and never runs SQL. The JSON form is byte-stable and pinned by
`descriptor/testdata/migrations.golden.json`.
