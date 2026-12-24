package migration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/concertalis/persistence"
)

var dropTablePattern = regexp.MustCompile(`(?i)\bdrop\s+table\b`)

var errPlanSatisfied = errors.New("migration: plan already satisfied")

// Runner plans and applies the migrations of one Set against one database.
// It holds no connection between calls and writes no logs.
type Runner struct {
	db          *sql.DB
	dialect     persistence.Dialect
	dialectName string
	set         *Set
	table       string
	lockTimeout time.Duration
}

// New returns a Runner over db, dialect and set. It validates its arguments
// and options without touching the database.
func New(db *sql.DB, dialect persistence.Dialect, set *Set, opts ...Option) (*Runner, error) {
	if db == nil {
		return nil, errors.New("migration: nil database")
	}
	if dialect == nil {
		return nil, errors.New("migration: nil dialect")
	}
	if set == nil {
		return nil, errors.New("migration: nil migration set")
	}
	cfg := applyOptions(opts, config{
		table:       defaultTable,
		lockTimeout: defaultLockTimeout,
	})
	if err := validateTableName(cfg.table); err != nil {
		return nil, err
	}
	if cfg.lockTimeout <= 0 {
		return nil, fmt.Errorf("migration: lock timeout must be positive, got %s", cfg.lockTimeout)
	}
	name := dialect.Name()
	if name != "sqlite" && name != "postgres" {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedDB, name)
	}
	return &Runner{
		db:          db,
		dialect:     dialect,
		dialectName: name,
		set:         set,
		table:       cfg.table,
		lockTimeout: cfg.lockTimeout,
	}, nil
}

func validateTableName(name string) error {
	if name == "" || len(name) > maxTableNameLength {
		return fmt.Errorf("migration: table name must be 1 to %d characters, got %q", maxTableNameLength, name)
	}
	if name[0] < 'a' || name[0] > 'z' {
		return fmt.Errorf("migration: table name must start with a lowercase letter, got %q", name)
	}
	for index := 1; index < len(name); index++ {
		c := name[index]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return fmt.Errorf("migration: table name uses only lowercase letters, digits and underscores, got %q", name)
		}
	}
	return nil
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// Status reads the history table without writing anything. A missing table is
// an empty history.
func (r *Runner) Status(ctx context.Context) (Status, error) {
	if err := checkContext(ctx); err != nil {
		return Status{}, err
	}
	entries, err := r.readHistoryReadOnly(ctx)
	if err != nil {
		return Status{}, err
	}
	return Status{Entries: entries}, nil
}

func (r *Runner) readHistoryReadOnly(ctx context.Context) ([]StatusEntry, error) {
	switch r.dialectName {
	case "postgres":
		return r.pgReadHistoryReadOnly(ctx)
	case "sqlite":
		return r.sqliteReadHistoryReadOnly(ctx)
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedDB, r.dialectName)
	}
}

// Plan reads the history and returns the steps target would run. It writes
// nothing.
func (r *Runner) Plan(ctx context.Context, target Target, opts ...Option) (Plan, error) {
	if err := checkContext(ctx); err != nil {
		return Plan{}, err
	}
	cfg := applyOptions(opts, config{})
	history, err := r.readHistoryReadOnly(ctx)
	if err != nil {
		return Plan{}, err
	}
	plan, err := r.buildPlan(history, target, cfg.allowOutOfOrder)
	if err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// Apply runs the steps of plan. It confirms destructive steps first, locks
// the database, re-reads the history and refuses a stale plan without
// changing anything.
func (r *Runner) Apply(ctx context.Context, plan Plan, opts ...Option) (Report, error) {
	if err := checkContext(ctx); err != nil {
		return Report{}, err
	}
	cfg := applyOptions(opts, config{})
	allowOutOfOrder := plan.outOfOrder || cfg.allowOutOfOrder
	if !cfg.allowDestructive {
		if err := checkDestructive(plan.Steps); err != nil {
			return Report{}, err
		}
	}
	switch r.dialectName {
	case "postgres":
		return r.applyPostgres(ctx, plan, cfg.allowDestructive, allowOutOfOrder)
	case "sqlite":
		return r.applySQLite(ctx, plan, cfg.allowDestructive, allowOutOfOrder)
	default:
		return Report{}, fmt.Errorf("%w: %q", ErrUnsupportedDB, r.dialectName)
	}
}

// Resolve marks a running version applied or removes its running row so it
// can be attempted again.
func (r *Runner) Resolve(ctx context.Context, version int64, resolution Resolution) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if resolution != MarkApplied && resolution != MarkNotApplied {
		return fmt.Errorf("migration: unknown resolution %q, want %s or %s", resolution, MarkApplied, MarkNotApplied)
	}
	if version <= 0 {
		return fmt.Errorf("migration: version must be positive, got %d", version)
	}
	migration, ok := r.set.lookup(version)
	if !ok {
		return stepError(version, r.missingFile(version, ""), DirectionUp, ErrMissing)
	}
	file := migration.Up.File
	switch r.dialectName {
	case "postgres":
		return r.resolvePostgres(ctx, version, resolution, file)
	case "sqlite":
		return r.resolveSQLite(ctx, version, resolution, file)
	default:
		return fmt.Errorf("%w: %q", ErrUnsupportedDB, r.dialectName)
	}
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		return errors.New("migration: nil context")
	}
	if err := ctx.Err(); err != nil {
		return contextError(err, context.Cause(ctx))
	}
	return nil
}

func (r *Runner) buildPlan(history []StatusEntry, target Target, allowOutOfOrder bool) (Plan, error) {
	if err := validateTarget(target); err != nil {
		return Plan{}, err
	}
	applied := make(map[int64]StatusEntry)
	var highestApplied int64
	for _, entry := range history {
		switch entry.State {
		case StateRunning:
			file := r.missingFile(entry.Version, entry.Name)
			direction := DirectionUp
			if target.direction == DirectionDown {
				direction = DirectionDown
			}
			if migration, ok := r.set.lookup(entry.Version); ok {
				file = migration.Up.File
			}
			return Plan{}, stepError(entry.Version, file, direction, ErrUnfinished)
		case StateApplied:
			migration, ok := r.set.lookup(entry.Version)
			if !ok {
				return Plan{}, stepError(entry.Version, r.missingFile(entry.Version, entry.Name), DirectionUp, ErrMissing)
			}
			if migration.Name != entry.Name || migration.Checksum != entry.Checksum {
				return Plan{}, stepError(entry.Version, migration.Up.File, DirectionUp,
					fmt.Errorf("%w: recorded checksum %s, file checksum %s; recorded name %s, file name %s",
						ErrEdited, entry.Checksum, migration.Checksum, entry.Name, migration.Name))
			}
			applied[entry.Version] = entry
			if entry.Version > highestApplied {
				highestApplied = entry.Version
			}
		default:
			return Plan{}, stepError(entry.Version, r.missingFile(entry.Version, entry.Name), DirectionUp,
				fmt.Errorf("migration: unknown history state %q", entry.State))
		}
	}

	pending := make([]Migration, 0, len(r.set.migrations))
	for _, migration := range r.set.migrations {
		if _, ok := applied[migration.Version]; ok {
			continue
		}
		pending = append(pending, migration)
	}
	if target.direction == DirectionUp && !allowOutOfOrder {
		for _, migration := range pending {
			if migration.Version < highestApplied {
				return Plan{}, stepError(migration.Version, migration.Up.File, DirectionUp,
					fmt.Errorf("%w: version %d is below applied version %d", ErrOutOfOrder, migration.Version, highestApplied))
			}
		}
	}

	plan := Plan{Direction: target.direction, target: target, outOfOrder: allowOutOfOrder}
	switch target.direction {
	case DirectionUp:
		for _, migration := range pending {
			if target.upTo && migration.Version > target.version {
				continue
			}
			step, err := r.buildStep(migration, DirectionUp, &migration.Up)
			if err != nil {
				return Plan{}, err
			}
			plan.Steps = append(plan.Steps, step)
		}
	case DirectionDown:
		appliedEntries := make([]StatusEntry, 0, len(applied))
		for _, entry := range applied {
			appliedEntries = append(appliedEntries, entry)
		}
		slices.SortFunc(appliedEntries, func(left, right StatusEntry) int {
			switch {
			case left.Version > right.Version:
				return -1
			case left.Version < right.Version:
				return 1
			default:
				return 0
			}
		})
		if len(appliedEntries) > target.steps {
			appliedEntries = appliedEntries[:target.steps]
		}
		for _, entry := range appliedEntries {
			migration, _ := r.set.lookup(entry.Version)
			if migration.Down == nil {
				return Plan{}, stepError(migration.Version, r.derivedDownFile(migration), DirectionDown, ErrNoDown)
			}
			step, err := r.buildStep(migration, DirectionDown, migration.Down)
			if err != nil {
				return Plan{}, err
			}
			plan.Steps = append(plan.Steps, step)
		}
	}
	return plan, nil
}

// targetForRemaining derives the target checked before one step runs. Up plans
// keep their original target; a down plan checks the remaining planned steps
// against the same number of highest applied versions, so rolling back the first
// steps of a longer plan does not make the rest stale.
func targetForRemaining(plan Plan, remaining []Step) Target {
	if plan.Direction == DirectionDown {
		return Down(len(remaining))
	}
	return plan.target
}

func validateTarget(target Target) error {
	switch target.direction {
	case DirectionUp:
		if target.upTo && target.version <= 0 {
			return fmt.Errorf("migration: UpTo version must be positive, got %d", target.version)
		}
		return nil
	case DirectionDown:
		if target.steps <= 0 {
			return fmt.Errorf("migration: Down steps must be positive, got %d", target.steps)
		}
		return nil
	default:
		return errors.New("migration: invalid target")
	}
}

func (r *Runner) buildStep(migration Migration, direction Direction, script *Script) (Step, error) {
	if script == nil {
		return Step{}, stepError(migration.Version, migration.Up.File, direction, ErrNoDown)
	}
	if script.ForeignKeysOff && r.dialectName == "postgres" {
		return Step{}, stepError(migration.Version, script.File, direction,
			fmt.Errorf("%w: version %d uses foreign-keys-off", ErrForeignKeysOff, migration.Version))
	}
	reasons := append([]string(nil), script.reasons...)
	if direction == DirectionDown {
		reasons = append([]string{"rollback"}, reasons...)
	}
	warnings := []string(nil)
	if r.dialectName == "sqlite" && !script.ForeignKeysOff && dropTablePattern.MatchString(script.SQL) {
		warnings = append(warnings, fmt.Sprintf(
			"version %d %s script contains DROP TABLE without foreign-keys-off; on SQLite rebuilding a parent table can delete child rows through ON DELETE CASCADE",
			migration.Version, direction))
	}
	return Step{
		Version:            migration.Version,
		Name:               migration.Name,
		Direction:          direction,
		File:               script.File,
		Checksum:           migration.Checksum,
		Destructive:        len(reasons) > 0,
		DestructiveReasons: reasons,
		NoTransaction:      script.NoTransaction,
		ForeignKeysOff:     script.ForeignKeysOff,
		Warnings:           warnings,
		sql:                script.SQL,
	}, nil
}

func checkDestructive(steps []Step) error {
	for _, step := range steps {
		if !step.Destructive {
			continue
		}
		return stepError(step.Version, step.File, step.Direction,
			fmt.Errorf("%w: %s", ErrNotConfirmed, strings.Join(step.DestructiveReasons, ", ")))
	}
	return nil
}

func checkPlanMatches(plan Plan, expected Plan) error {
	if stepsEqual(plan.Steps, expected.Steps) {
		return nil
	}
	var step Step
	switch {
	case len(plan.Steps) > len(expected.Steps):
		step = plan.Steps[len(expected.Steps)]
	case len(expected.Steps) > len(plan.Steps):
		step = expected.Steps[len(plan.Steps)]
	case len(plan.Steps) > 0:
		step = expected.Steps[len(expected.Steps)-1]
	default:
		step = Step{Direction: plan.Direction}
	}
	return stepError(step.Version, step.File, step.Direction,
		fmt.Errorf("%w: plan has %d step(s), history expects %d", ErrPlanStale, len(plan.Steps), len(expected.Steps)))
}

func stepsEqual(left, right []Step) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		a, b := left[index], right[index]
		if a.Version != b.Version || a.Name != b.Name || a.Direction != b.Direction ||
			a.File != b.File || a.Checksum != b.Checksum || a.Destructive != b.Destructive ||
			a.NoTransaction != b.NoTransaction || a.ForeignKeysOff != b.ForeignKeysOff || a.sql != b.sql {
			return false
		}
		if !slices.Equal(a.DestructiveReasons, b.DestructiveReasons) || !slices.Equal(a.Warnings, b.Warnings) {
			return false
		}
	}
	return true
}

// savepointCleanupFailed reports whether err carries anything beyond the
// script error itself, meaning the savepoint could not be rolled back or
// released and the step's work may not be undone.
func savepointCleanupFailed(err, scriptErr error) bool {
	if err == nil {
		return false
	}
	if scriptErr != nil && errors.Is(scriptErr, err) {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if savepointCleanupFailed(child, scriptErr) {
				return true
			}
		}
		return false
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		if next := single.Unwrap(); next != nil {
			return savepointCleanupFailed(next, scriptErr)
		}
	}
	return true
}

func (r *Runner) missingFile(version int64, name string) string {
	if name == "" {
		return path.Join(r.set.dir, fmt.Sprintf("%d.up.sql", version))
	}
	return path.Join(r.set.dir, fmt.Sprintf("%d_%s.up.sql", version, name))
}

func (r *Runner) derivedDownFile(migration Migration) string {
	trimmed := strings.TrimSuffix(migration.Up.File, ".up.sql")
	return trimmed + ".down.sql"
}

// joinCause joins an error with the context error and cause when the context
// has ended, without duplicating one the error already carries.
func joinCause(ctx context.Context, err error) error {
	if ctx == nil {
		return err
	}
	return contextError(err, ctx.Err(), context.Cause(ctx))
}

// persistenceContext returns a context for the persistence runner whose
// cancellation cause can be compared safely, plus a cleanup function. The
// persistence package joins the context cause with errors.Is, which panics for
// a cause whose type is comparable but whose value is not; an unsafe cause is
// replaced there by the context error and still reaches the caller through the
// original context. Done, Deadline and Err come straight from the parent so
// cancellation is immediate.
func persistenceContext(parent context.Context) (context.Context, func()) {
	if parent == nil {
		return context.Background(), func() {}
	}
	if parent.Done() == nil && parent.Err() == nil {
		return parent, func() {}
	}
	base, cancel := context.WithCancelCause(context.WithoutCancel(parent))
	setCause := func() {
		cause := context.Cause(parent)
		if cause == nil || !comparableError(cause) {
			cause = parent.Err()
		}
		if cause == nil {
			cause = context.Canceled
		}
		cancel(cause)
	}
	if parent.Err() != nil {
		setCause()
		return persistenceContextValue{parent: parent, base: base}, func() { cancel(context.Canceled) }
	}
	stop := context.AfterFunc(parent, setCause)
	return persistenceContextValue{parent: parent, base: base}, func() {
		stop()
		cancel(context.Canceled)
	}
}

type persistenceContextValue struct {
	parent context.Context
	base   context.Context
}

func (c persistenceContextValue) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c persistenceContextValue) Done() <-chan struct{}       { return c.parent.Done() }
func (c persistenceContextValue) Err() error                  { return c.parent.Err() }
func (c persistenceContextValue) Value(key any) any           { return c.base.Value(key) }

// checkFinishedRows turns the final state write of a no-transaction step into a
// step error, including when the row was changed or removed by another process
// while the script ran and the guarded write matched no row.
func checkFinishedRows(version int64, file string, direction Direction, result sql.Result, execErr error) error {
	if execErr != nil {
		return stepError(version, file, direction, execErr)
	}
	affected, affectedErr := result.RowsAffected()
	if affectedErr != nil {
		return stepError(version, file, direction, fmt.Errorf("read history row update result: %w", affectedErr))
	}
	if affected == 0 {
		return stepError(version, file, direction,
			errors.New("the step finished, but its history row is no longer running; another process may have resolved it"))
	}
	return nil
}

const stateSaveTimeout = 5 * time.Second

// stateContext returns a short context that survives cancellation of ctx, for
// saving a finished no-transaction step's state after its script succeeded.
func stateContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), stateSaveTimeout)
}

// sqliteTimeFormat renders a UTC time for the SQLite TIMESTAMP-like TEXT
// columns.
func sqliteTimeFormat(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}
