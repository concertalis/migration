package migration

import (
	"time"
)

const (
	defaultTable       = "concertalis_migrations"
	defaultLockTimeout = time.Minute
	maxTableNameLength = 63
)

// Migration is one version with its up script and optional down script.
//
//nolint:govet // fieldalignment: public declaration order mirrors the ADR.
type Migration struct {
	Version  int64
	Name     string
	Up       Script
	Down     *Script
	Checksum string
}

// Script is one SQL file and its directives.
//
//nolint:govet // fieldalignment: public declaration order mirrors the ADR.
type Script struct {
	File           string
	SQL            string
	Destructive    bool
	NoTransaction  bool
	ForeignKeysOff bool

	reasons []string
}

// Set is a validated, sorted collection of migrations. It writes nothing and
// is safe to share for reading.
type Set struct {
	dir        string
	migrations []Migration
}

// Migrations returns a copy of the migrations sorted by version.
func (s *Set) Migrations() []Migration {
	if s == nil {
		return nil
	}
	out := make([]Migration, len(s.migrations))
	for i, item := range s.migrations {
		out[i] = cloneMigration(item)
	}
	return out
}

// Lookup returns the migration with version.
func (s *Set) Lookup(version int64) (Migration, bool) {
	if s == nil {
		return Migration{}, false
	}
	for _, item := range s.migrations {
		if item.Version == version {
			return cloneMigration(item), true
		}
	}
	return Migration{}, false
}

// LookupInternal returns the migration without cloning. Callers must not
// mutate the result.
func (s *Set) lookup(version int64) (Migration, bool) {
	if s == nil {
		return Migration{}, false
	}
	for _, item := range s.migrations {
		if item.Version == version {
			return item, true
		}
	}
	return Migration{}, false
}

func cloneMigration(item Migration) Migration {
	out := item
	if item.Down != nil {
		down := *item.Down
		down.reasons = append([]string(nil), item.Down.reasons...)
		out.Down = &down
	}
	out.Up.reasons = append([]string(nil), item.Up.reasons...)
	return out
}

// Target selects the migrations a Plan contains.
type Target struct {
	direction Direction
	upTo      bool
	version   int64
	steps     int
}

// Up targets every pending migration.
func Up() Target { return Target{direction: DirectionUp} }

// UpTo targets pending migrations up to and including version.
func UpTo(version int64) Target {
	return Target{direction: DirectionUp, upTo: true, version: version}
}

// Down targets the last steps applied migrations in descending order.
func Down(steps int) Target {
	return Target{direction: DirectionDown, steps: steps}
}

type config struct {
	table            string
	lockTimeout      time.Duration
	allowDestructive bool
	allowOutOfOrder  bool
}

// Option configures a Runner, Plan or Apply call as described in ADR 0001.
type Option func(*config)

// WithTable sets the history table name.
func WithTable(name string) Option {
	return func(cfg *config) { cfg.table = name }
}

// WithLockTimeout bounds waiting for the migration lock.
func WithLockTimeout(d time.Duration) Option {
	return func(cfg *config) { cfg.lockTimeout = d }
}

// AllowDestructive confirms destructive steps in a plan.
func AllowDestructive() Option {
	return func(cfg *config) { cfg.allowDestructive = true }
}

// AllowOutOfOrder permits pending versions below an applied version.
func AllowOutOfOrder() Option {
	return func(cfg *config) { cfg.allowOutOfOrder = true }
}

func applyOptions(opts []Option, base config) config {
	cfg := base
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// State is the state stored in the history table.
type State string

// History row states.
const (
	StateApplied State = "applied"
	StateRunning State = "running"
)

// StatusEntry is one history row.
//
//nolint:govet // fieldalignment: public declaration order mirrors the ADR.
type StatusEntry struct {
	Version    int64
	Name       string
	Checksum   string
	State      State
	StartedAt  time.Time
	FinishedAt time.Time
}

// Status is the history as read by Status.
type Status struct {
	Entries []StatusEntry
}

// Step is one planned migration script.
//
//nolint:govet // fieldalignment: public declaration order mirrors the ADR.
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

	sql string
}

// Plan is the list of steps a target produces at plan time.
type Plan struct {
	Direction Direction
	Steps     []Step

	target     Target
	outOfOrder bool
}

// CompletedStep is one step that finished successfully.
//
//nolint:govet // fieldalignment: public declaration order mirrors the ADR.
type CompletedStep struct {
	Version   int64
	Name      string
	Direction Direction
	File      string
}

// Report lists the steps that completed before Apply returned.
type Report struct {
	Direction Direction
	Steps     []CompletedStep
}

// Resolution is the decision passed to Resolve for a running row.
type Resolution string

// Resolve decisions.
const (
	MarkApplied    Resolution = "applied"
	MarkNotApplied Resolution = "not_applied"
)
