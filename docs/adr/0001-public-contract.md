# ADR 0001: The Migration public contract

- **Status:** Accepted
- **Date:** 2026-12-24
- **Deciders:** Phillarmonic Software (acceptance by the maintainer, Andy)
- **Scope:** the public API of `github.com/concertalis/migration` and its
  `command` module for v0.1.0, the SQL file format, the history table, locking,
  limits and the descriptor package
- **Sources:** Concertalis ecosystem specification §6 (Migrations); the
  accepted Persistence public contract ADR; database probes on Go 1.27.5,
  PostgreSQL 18, pgx v5.13.0 and modernc.org/sqlite v1.64.0

## Context

Migration changes a database's structure in numbered steps on SQLite and
PostgreSQL. A step is a SQL file; the history of applied versions and the
checksum of each applied file live in a table in the same database. The
runner must be safe when two processes try at once, must refuse an edited or
missing file, must not lose data without explicit confirmation, and must
leave an unfinished non-transactional step for a person to resolve instead of
guessing.

The database probes found several behaviours the design has to respect:

- A script can contain `COMMIT;` or `COMMIT; BEGIN;`. Running it directly in a
  driver transaction returns no error, while running it inside
  `persistence.Tx.Savepoint` fails, which is why every normal step runs inside
  a savepoint.
- SQLite rebuilds a parent table by deleting child rows when foreign keys are
  on. `PRAGMA foreign_keys = OFF` inside a transaction changes nothing; it must
  be set on the connection before the transaction starts. The setting is
  restored on that same connection afterwards; the connection is not thrown
  away, because with `sqlite.OpenMemory` that would delete the database.
- PostgreSQL waits for `pg_advisory_lock` deadlock against `CREATE INDEX
  CONCURRENTLY`; polling `pg_try_advisory_lock` does not. A `*sql.Conn` returns
  to the pool with its session lock still held. A `pg_dump` header sets an
  empty `search_path`, which stays on the pooled connection until `RESET ALL`.
- A statement error can hide a script that continued past a `COMMIT`; a
  commit whose outcome is unknown must be reported, never retried.

## Decision

### 1. Modules, package names and dependencies

The root module is `github.com/concertalis/migration` with package name
`migration`. It records `go 1.27` and requires only
`github.com/concertalis/persistence v0.1.0`: no database driver, no `console`,
and no `replace`. Applications or test modules bring the database driver.

The command helpers live in a second module,
`github.com/concertalis/migration/command`, because they require
`github.com/concertalis/console v0.2.0`. It requires the root module through
`replace github.com/concertalis/migration => ../` for local builds. The
replace has no effect for people who install the module. The root module never
imports it.

`internal/sqltest` is a third, test-only module with the real database drivers
and the adapters at `v0.1.0`. It is not importable outside this repository.

The planned design says this component has no optional modules. ADR 0001 keeps
one optional module, `command`, which was accepted with this record. The
reason is that the `concertalis` CLI never runs the application and has no
database driver, so it cannot apply migrations itself; the application's own
`console` program needs a supported way to expose the runner.

### 2. SQL files and loading

The source is an `fs.FS`, so `embed` works. Files live in one directory passed
to `Load`. The accepted names are:

```text
0001_create_users.up.sql
0001_create_users.down.sql
```

The version is a positive `int64`, so numbers sort as numbers (2 before 10)
and timestamp versions such as `20261224153000` fit. The name is lowercase
letters, digits and underscores and must not be empty. A down file is
optional.

Loading refuses, collecting every problem in one `*LoadError`:

- two files with the same version and direction;
- a down file without an up file;
- different names for the same version;
- an empty script, meaning no SQL after whitespace, comments and directives;
- any other `.sql` file name, including wrong case or a missing name;
- an unknown directive, a non-positive version that overflows `int64`, or
  `foreign-keys-off` combined with `no-transaction`;
- a nested `/*` inside a block comment or a block comment that never ends,
  each with its line.

Files that do not end in `.sql` are ignored. Problems are sorted by version,
direction and file name so the error is deterministic.

Directives are `--` comment lines at the top of a file, before the first SQL
statement. Blank lines, ordinary line comments and block comments may appear
among them, including before a directive. A directive line below the first
statement, a directive with wrong capitals or spacing, and an unknown
directive are all load errors with the file and line. Directive text inside a
quoted string or a PostgreSQL dollar-quoted body is not a directive. A block
comment ends at the first `*/`, as SQLite does; a `/*` inside a block comment
and a block comment that never ends are load errors with their line. One shared
scanner handles directives, statement counting and the leading words used for
the transaction-control check, so those checks always agree about comments and
quotes. The known directives are:

| Directive | Meaning |
|---|---|
| `-- migration: destructive` | Needs explicit confirmation |
| `-- migration: no-transaction` | Runs outside a transaction; exactly one SQL statement |
| `-- migration: foreign-keys-off` | SQLite only: foreign keys are off during this step |

A `no-transaction` script is checked at load time to contain exactly one SQL
statement, ignoring comments, quoted strings and empty statements. The leading
words are those of the first real statement, so any number of leading
semicolons with spaces or comments between them do not hide a transaction
command. The check applies to both SQL flavours, including PostgreSQL dollar
quoting. Its statement must not be a transaction control command: `BEGIN`,
`START TRANSACTION`, `COMMIT`, `END`, `ROLLBACK`, `ABORT`, `SAVEPOINT`,
`RELEASE` or `PREPARE TRANSACTION` is a load error. On PostgreSQL,
`foreign-keys-off` is refused when a plan includes that step, before
anything runs.

A file may start with a UTF-8 byte order mark; the loader removes it before
parsing, so the SQL sent to the database never carries the mark. The checksum
is the lowercase hex SHA-256 of the up file with the leading byte order mark
removed and every CRLF changed to LF. A Windows checkout therefore has the
same checksum as a Unix one, and a BOM makes no difference. The checksum covers
directives and comments, because they are part of the file.

### 3. Exported API

```go
package migration

type Direction string

const (
	DirectionUp   Direction = "up"
	DirectionDown Direction = "down"
)

type Script struct {
	File           string
	SQL            string
	Destructive    bool
	NoTransaction  bool
	ForeignKeysOff bool
}

type Migration struct {
	Version  int64
	Name     string
	Up       Script
	Down     *Script
	Checksum string
}

type Set struct{ /* unexported */ }

func Load(files fs.FS, dir string) (*Set, error)
func (s *Set) Migrations() []Migration
func (s *Set) Lookup(version int64) (Migration, bool)

type LoadProblem struct {
	File    string
	Line    int
	Version int64
	Message string
}

type LoadError struct {
	Problems []LoadProblem
}

func (e *LoadError) Error() string

type Target struct{ /* unexported */ }

func Up() Target
func UpTo(version int64) Target
func Down(steps int) Target

type Option func(*config) // config is unexported
func WithTable(name string) Option
func WithLockTimeout(d time.Duration) Option
func AllowDestructive() Option
func AllowOutOfOrder() Option

type State string

const (
	StateApplied State = "applied"
	StateRunning State = "running"
)

type StatusEntry struct {
	Version    int64
	Name       string
	Checksum   string
	State      State
	StartedAt  time.Time
	FinishedAt time.Time
}

type Status struct {
	Entries []StatusEntry
}

type Step struct {
	Version            int64
	Name               string
	Direction          Direction
	File               string
	Checksum           string
	Destructive        bool
	DestructiveReasons []string
	NoTransaction      bool
	ForeignKeysOff     bool
	Warnings           []string
}

type Plan struct {
	Direction Direction
	Steps     []Step
	// unexported target and option state
}

type CompletedStep struct {
	Version   int64
	Name      string
	Direction Direction
	File      string
}

type Report struct {
	Direction Direction
	Steps     []CompletedStep
}

type Resolution string

const (
	MarkApplied    Resolution = "applied"
	MarkNotApplied Resolution = "not_applied"
)

type StepError struct {
	Version   int64
	File      string
	Direction Direction
	Err       error
}

func (e *StepError) Error() string
func (e *StepError) Unwrap() error

var (
	ErrEdited         = errors.New("migration: applied migration file changed")
	ErrMissing        = errors.New("migration: applied migration file is missing")
	ErrOutOfOrder     = errors.New("migration: pending version is lower than an applied version")
	ErrPlanStale      = errors.New("migration: plan is stale")
	ErrUnfinished     = errors.New("migration: a step is unfinished; it may still be running in another process, so a person must check before using Resolve")
	ErrNotConfirmed   = errors.New("migration: destructive step needs confirmation")
	ErrNoDown         = errors.New("migration: no down file for applied version")
	ErrLockTimeout    = errors.New("migration: lock timeout")
	ErrNotRunning     = errors.New("migration: no running step for version")
	ErrUnsupportedDB  = errors.New("migration: unsupported database dialect")
	ErrForeignKeysOff = errors.New("migration: foreign-keys-off is only supported by SQLite")
)

type Runner struct{ /* unexported */ }

func New(db *sql.DB, dialect persistence.Dialect, set *Set, opts ...Option) (*Runner, error)
func (r *Runner) Status(ctx context.Context) (Status, error)
func (r *Runner) Plan(ctx context.Context, target Target, opts ...Option) (Plan, error)
func (r *Runner) Apply(ctx context.Context, plan Plan, opts ...Option) (Report, error)
func (r *Runner) Resolve(ctx context.Context, version int64, resolution Resolution) error
```

`New` checks its arguments and options without touching the database. It
refuses a nil database, nil dialect, nil set, a dialect whose `Name` is not
`sqlite` or `postgres`, an invalid table name and a non-positive lock timeout.
The default table is `concertalis_migrations` and the default lock timeout is
one minute. `WithTable` accepts only lowercase letters, digits and underscores,
starting with a letter, up to 63 characters.

`Option` names configure the call they are passed to: `WithTable` and
`WithLockTimeout` configure `New`, `AllowDestructive` configures `Apply`, and
`AllowOutOfOrder` configures `Plan` (and `Apply`, where it also covers a plan
created without the option). Passing an option to a call it does not affect is
harmless.

An error that concerns one step is a `*StepError`, naming the version, file
and direction, and unwrapping to the sentinel and to the driver's error.
`errors.Is` and `errors.As` reach the driver's error. When a step is cancelled,
the context error and its cause are reported once rather than at each
wrapping layer, while `errors.Is` still reaches both and the driver's error.
Any error type can be a cancellation cause: one Go cannot compare, including a
comparable type that holds an uncomparable value in an interface field, does
not panic when the error is rendered, and `errors.Is` and `errors.As` still
reach the cause.
The library adds no SQL text, query arguments or connection strings to its own
errors; a driver's own message can quote part of the failing script. The library writes no logs and
captures no global state.

### 4. History table and reading without writes

One row per version:

| Column | Meaning |
|---|---|
| `version` | Primary key, positive integer |
| `name` | Migration name |
| `checksum` | SHA-256 of the up file |
| `state` | `applied` or `running` |
| `started_at` | Start time in UTC, RFC 3339 |
| `finished_at` | Finish time in UTC, RFC 3339, null while running |

On PostgreSQL `version` is `BIGINT`, times are `TIMESTAMPTZ`; on SQLite
`version` is `INTEGER` and times are `TEXT`. The table name is
double-quoted. On PostgreSQL the runner reads `current_schema()` once at the
start of each operation and uses the quoted full name `schema.table` for every
statement, because a migration script can change `search_path`. The catalog
lookup is read-only: `sqlite_master` on SQLite and
`information_schema.tables` on PostgreSQL.

`Status` and `Plan` write nothing, including the history table. They treat a
missing table as an empty history. The first `Apply` that has work to do
creates it; a plan with no steps writes nothing either.

`Apply` checks confirmation and validates the plan before creating the table
or running any step.

### 5. Checks before anything runs

Every `Plan` and `Apply` reads the fresh history and refuses:

- a row in state `running` with `ErrUnfinished`, naming its version and file,
  saying it may still be running in another process and that a person must
  check before using `Resolve`;
- an applied version whose current file is missing, with `ErrMissing`;
- an applied version whose current checksum or name differs, with `ErrEdited`,
  naming the version and both checksums;
- a pending version lower than the highest applied version, with
  `ErrOutOfOrder`, unless `AllowOutOfOrder()` is passed (applies to `Up`
  plans; rolling back higher versions is allowed);
- a rollback step whose applied version has no down file, with `ErrNoDown`.

A destructive step also carries `DestructiveReasons`, for example `rollback`,
`migration: destructive directive`, `contains DROP`, `contains TRUNCATE` or
`contains DELETE`. A step is destructive when it goes down, has the directive,
or contains one of those words as a whole word anywhere in the file,
case-insensitively, including comments. Parts of longer identifiers such as
`deleted_at` or `dropdown` do not match. `Apply` refuses a plan with any destructive step unless
`AllowDestructive()` is passed, with `ErrNotConfirmed`, before running any
step, including harmless steps earlier in the plan. This search is a simple
word search: it does not prove that the other steps are safe, and an `UPDATE`
can also destroy data.

On SQLite, a step whose script contains `DROP TABLE` without `foreign-keys-off`
gets a warning on that step explaining that rebuilding a parent table this way
can delete child rows through `ON DELETE CASCADE`.

### 6. Plans, applying and rolling back

`Up()` plans every pending version in ascending order. `UpTo(version)` plans
pending versions up to and including `version`. `Down(steps)` plans the last
`steps` applied versions in descending order; a non-positive count is an
error. Steps in a plan carry the file, checksum, direction and directive
flags.

`Apply` runs the plan's steps in order. Under the lock it reads the history
again and recomputes the plan for the caller's target; if the steps differ,
it returns `ErrPlanStale` without changing anything. During a multi-step
rollback, each remaining step is compared with the same number of highest
applied versions, so rolling back the first steps of a longer plan does not
make the rest stale, while a peer that rolled back or applied a version in
between still makes the plan stale. When the fresh history already satisfies
an `Up` plan because somebody else applied all of its remaining steps, `Apply`
succeeds without doing anything; a rollback plan whose steps are no longer the
next highest applied versions is stale. After a step fails,
earlier completed steps stay committed and are listed in the returned
`Report`; the failed step is not listed as completed and the error stops the
plan. A commit error joined with `persistence.ErrCommit` keeps that error
reachable and is never retried.

A normal step, up or down, runs the script and its history change in one
transaction:

- up inserts the `applied` row; down deletes the version's row; on
  PostgreSQL the runner resets the role and session authorization inside the
  transaction before writing the history row, so a script that ran `SET ROLE`
  or `SET SESSION AUTHORIZATION` cannot make a good step fail;
- the script runs inside `persistence.Tx.Savepoint`, so a `COMMIT` in the
  script fails instead of silently committing. A normal-step script failure
  says that part of the script may already be saved only when the savepoint
  could not be rolled back or released; otherwise it says the step was undone,
  and the history gets no `applied` row either way;
- the history row has the step's start and finish times; on SQLite
  `started_at` is taken before the script runs.

A `no-transaction` step saves a `running` row first, runs its single statement
outside a transaction, then marks it `applied` with a finish time on success.
When the statement has succeeded, the finishing write uses a short context of
its own that ignores cancellation of the step context, so a context that ends
at that moment does not leave a finished step `running`. After a failure or a
crash the row stays `running` and blocks every operation except `Status` and
`Resolve`. The finishing write is guarded by `state = 'running'`; if another
process resolved the row in between and the write changes no row, `Apply`
returns an error saying the history row is no longer running rather than
reporting success. A `no-transaction` rollback marks the row
`running`, runs the down script, then deletes the row on success; failure
leaves it `running`.

`Resolve` requires a running row for the version and one of the two
resolutions. `MarkApplied` changes it to `applied` with a finish time;
`MarkNotApplied` deletes the row so the step can be attempted again. Any other
version returns `ErrNotRunning` (or `ErrMissing` when the set has no such
version), naming the version and file. Resolve takes the same lock as Apply.
On PostgreSQL that advisory lock makes `Resolve` wait while the running
process still holds it; on SQLite the runner cannot know whether the other
process is alive, so a person must check before calling `Resolve`.

### 7. Locking and limits

Waiting for a lock is bounded by `WithLockTimeout`, one minute by default,
and by the operation's context. A context that ends returns its error and
cause; reaching the timeout returns `ErrLockTimeout`. `Status` and `Plan`
take no lock and write nothing, so they do not wait for a peer.

**PostgreSQL.** `Apply` and `Resolve` check out one `*sql.Conn` for the whole
operation. They take a session advisory lock by polling
`pg_try_advisory_lock($1)` until it succeeds, the context ends or the timeout
elapses; they never use the blocking call. The key is the first eight bytes,
big-endian, of SHA-256 over the schema, a NUL byte and the table name. All
statements run on that connection, so a pool with one connection cannot hang.
Before writing a normal step's history row, and after a no-transaction
statement succeeds, it resets the role and session authorization on the
connection. After each completed step it executes `RESET ROLE`,
`RESET SESSION AUTHORIZATION` and `RESET ALL` with a fresh short context when
the step context has ended. If that reset fails, `Apply` stops before the next
step, returns an error, and still lists the step that finished in the report.
A failed step does not run another reset: `Apply` returns its error and discards
the connection on the way out, so a cancelled step does not add a reset error.
At the end of `Apply`/`Resolve`, including on cancellation or panic, it discards
the connection by returning `driver.ErrBadConn` from `Conn.Raw`, so neither the
session lock nor any session setting reaches the pool. `RESET ALL`, `RESET
ROLE` and `RESET SESSION AUTHORIZATION` return the connection to the settings
from the start of the connection: a setting the application makes with its own
`SET` after connecting is lost after the first step, so such settings belong
in the connection string. PostgreSQL needs a direct connection or a pooler in
session mode; a transaction-mode pooler cannot keep a session advisory lock.

**SQLite.** Each step is one write transaction. It is begun through the
Persistence runner, its first statement is a write, and it re-reads the
history before running the script. If beginning fails with a conflict, it
tries again until the lock timeout; a script that has started is never
retried. A long step makes a waiting runner wait and then succeed. SQLite
A `PRAGMA` in a SQLite script other than `foreign_keys` and `busy_timeout`
stays on the pooled connection, because the runner only restores those two
connection settings. SQLite connections are never thrown away on the normal
path: they are returned to the pool after `foreign_keys` is put back to its
earlier value. If restoring
`foreign_keys` itself fails, the runner returns an error, discards that
connection instead of returning it to the pool with foreign keys off, and still
lists the step that finished in the report because its history row was saved;
on an `OpenMemory` database discarding a connection deletes the database, so
that path is reserved for the restore failure.

### 8. SQLite foreign keys

For a step with `foreign-keys-off`, the runner checks out one connection,
reads `PRAGMA foreign_keys` and sets it to `OFF` before starting the
transaction. It records the multiset of `PRAGMA foreign_key_check` rows before
the script, runs the step, and runs the check again inside the transaction.
Any violation not present before the script rolls the transaction back and
returns a step error. A broken row that was already present before the step is
part of the baseline and does not fail the step, including in a `WITHOUT ROWID`
table where `foreign_key_check` has no row id. On every exit path it restores
`foreign_keys` to the earlier value (normally `ON`) and returns the connection
to the pool, unless the restore fails, in which case it returns an error,
discards the connection and still lists the finished step in the report. This
is how rebuilding a parent table keeps child rows and still refuses a new
broken reference.

### 9. The `command` module

```go
package command

type OpenFunc func(ctx context.Context, opts ...migration.Option) (*migration.Runner, error)

type Option func(*config) // config is unexported
func WithTable(name string) Option
func WithLockTimeout(d time.Duration) Option

type Waiter struct{ /* unexported */ }
func (w *Waiter) Wait()

func Database(open OpenFunc, opts ...Option) (console.TypedCommand, *Waiter)
```

`Database` returns a `console.TypedCommand` named `database` with five
subcommands:

| Command | Behaviour |
|---|---|
| `status` | Shows the history rows from `Runner.Status` |
| `plan` | Plans `Up()` and shows the steps; `--allow-out-of-order` is accepted |
| `migrate` | Plans and applies `Up()`; `--dry-run` returns the same data as `plan` without calling `Apply`; `--allow-destructive` is a `console` `Destructive` option and therefore also needs `--authorize`; `--allow-out-of-order` is accepted. When `Apply` reports `ErrPlanStale`, it plans again and continues; `Runner.Apply` itself remains strict, and any destructive step still needs confirmation on the replanned plan |
| `rollback` | Takes a positional `steps` integer defaulting to `1`, plans `Down(steps)`, and applies it; `--dry-run` returns the same plan data as `migrate --dry-run` without calling `Apply` or needing authorization; `--allow-destructive` is a `Destructive` option and needs `--authorize` |
| `resolve` | Takes positional `version` and `resolution` (`applied` or `not-applied`), calls `Runner.Resolve` |

The opener function is called only when a handler actually runs, not for
parsing, help or usage errors, and it receives the handler's context and the
runner options built from `WithTable`/`WithLockTimeout`, which it passes to
`migration.New`. Command results
have stable JSON fields, never contain SQL text or a connection string, and
list versions, names, files, checksums, states, destructive reasons and plan
steps. `migrate` shows the plan it runs in its result, and `--dry-run` returns
the same fields as `plan`. When `Apply` fails after some steps finished, the
`migrate` and `rollback` error message lists the completed versions.

The returned `*Waiter` tracks every handler that starts. `console.Run`
returns as soon as its context is cancelled and does not wait for a handler;
calling `Waiter.Wait()` after `console.Run` returns waits for the running
migration to stop and clean up before the program exits. `Wait` also marks the
waiter closed: a handler that had not registered before `Wait` returned, or
whose context had already ended, does not open the runner or start work. The example shows
this, and a test cancels during a step and waits.

### 10. Descriptor package

`github.com/concertalis/migration/descriptor` lives in the root module, in the
style of the Staffetta descriptor package. It reads migration files through the
same loader, never opens a database and never runs SQL. It exports
`SchemaVersion`, `SourceSpan`, `Node`, `Edge`, `Graph`, `Export(files fs.FS,
dir string) (Graph, error)` and `(Graph).JSON()`.

Each migration becomes one node in numeric version order with kind `migration`,
ID `migration:<version>`, the migration name, `schema_version` 1, a source span
pointing at line 1 of the up file, confidence `declared` and evidence
`sha256:<checksum>` from the loader's normalized checksum. The graph revision is
the SHA-256 of the canonical node and edge fields. Migration files declare no
explicit relationship and the intelligence edge vocabulary has no ordering
kind, so `edges` is an empty array; a future file directive would be required
before adding edges. The golden shape is pinned in
`descriptor/testdata/migrations.golden.json`.

### 11. Non-goals and limits

Not in v0.1.0: migrations written in Go, databases other than SQLite and
PostgreSQL, generating SQL from structs, running migrations automatically on
application start, new commands in the `concertalis` CLI, a public
`conformance` package, logging, metrics or telemetry. The plan asks for a
public `conformance` package; it is left out because nobody else implements a
migration database here, unlike a transaction dialect. The ADR records that
omission so Andy can accept or reject it.

A destructive confirmation is a keyword search, not a proof of safety. The
runner cannot see data loss performed by an `UPDATE`, a trigger, or a
function call. Backups before destructive steps and expand-and-contract
deployment (add a new column, deploy code that uses both, remove the old column
in a later migration) are operational rules documented in the guide.

SQLite ignores `PRAGMA foreign_keys` inside a transaction, and a script that
rebuilds a parent table with foreign keys on can delete child rows without an
error; the plan warning and the `foreign-keys-off` directive are the only
protections. PostgreSQL `CREATE INDEX CONCURRENTLY` and other statements that
cannot run in a transaction require `no-transaction`, which cannot roll back
automatically. The advisory lock requires a direct connection or a
session-mode pooler.

## Specification examples

The specification §6 has no Go code example for Migration, so there is no
example to amend. The API above is the contract.

## Validation

`internal/probe` compiled and used every proposed signature once under Go
1.27 and SQLite/PostgreSQL driver interfaces before the implementation task;
it was removed when the real code replaced it. The probe corrected the ADR
where a signature did not compile.

## Consequences

- The root module depends only on Persistence; a SQLite or PostgreSQL driver
  is chosen by the application or the test module.
- Two runners can run at once safely: PostgreSQL serialises them with a
  session advisory lock and throws the connection away; SQLite serialises each
  step in a write transaction and re-reads history inside it.
- Applied files are protected by checksums, and a Windows CRLF checkout does
  not look edited.
- Non-transactional steps never guess: a failure stays `running` and waits
  for a person to call `Resolve`.
- The `command` module is an optional add-on with one ecosystem dependency
  (`console`), named here because the planned design says no optional modules.
- The public `conformance` package is omitted; the ADR records the difference.
