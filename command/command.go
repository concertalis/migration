// Package command exposes the migration runner as console commands.
package command

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/concertalis/console"
	"github.com/concertalis/migration"
)

// OpenFunc opens the migration runner for one command handler. The handler
// passes the options built from WithTable and WithLockTimeout; the function is
// called only when a handler runs, never for parsing, help or usage errors.
type OpenFunc func(ctx context.Context, opts ...migration.Option) (*migration.Runner, error)

type config struct {
	options []migration.Option
}

// Option configures the runner options Database passes to OpenFunc.
type Option func(*config)

// WithTable sets the history table name.
func WithTable(name string) Option {
	return func(cfg *config) { cfg.options = append(cfg.options, migration.WithTable(name)) }
}

// WithLockTimeout bounds waiting for the migration lock.
func WithLockTimeout(d time.Duration) Option {
	return func(cfg *config) { cfg.options = append(cfg.options, migration.WithLockTimeout(d)) }
}

// Waiter tracks every handler that starts and waits for them to return.
type Waiter struct {
	mu     sync.Mutex
	wg     sync.WaitGroup
	closed bool
}

// Wait blocks until all handlers that have started have returned. Call it
// after console.Run returns so a cancelled handler can finish its clean-up. A
// handler that had not registered before Wait was called will not open the
// runner or start work when it runs later.
func (w *Waiter) Wait() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.wg.Wait()
}

func (w *Waiter) begin(ctx context.Context) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.closed {
		return errors.New("command: waiter has already returned")
	}
	w.wg.Add(1)
	return nil
}

func (w *Waiter) done() {
	if w != nil {
		w.wg.Done()
	}
}

//nolint:govet // fieldalignment: small handler environment, not hot.
type environment struct {
	open    OpenFunc
	options []migration.Option
	waiter  *Waiter
}

func (e *environment) handler(fn func(context.Context, console.Values, *migration.Runner) (any, error)) console.Handler {
	return func(ctx context.Context, values console.Values) (any, error) {
		if err := e.waiter.begin(ctx); err != nil {
			return nil, err
		}
		defer e.waiter.done()
		if e.open == nil {
			return nil, errors.New("command: nil open function")
		}
		runner, err := e.open(ctx, e.options...)
		if err != nil {
			return nil, err
		}
		if runner == nil {
			return nil, errors.New("command: open function returned a nil runner")
		}
		return fn(ctx, values, runner)
	}
}

// Database returns the database command tree and the Waiter that tracks its
// handlers.
func Database(open OpenFunc, opts ...Option) (console.TypedCommand, *Waiter) {
	cfg := config{}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	waiter := &Waiter{}
	env := &environment{open: open, options: cfg.options, waiter: waiter}

	allowDestructive := console.Option[bool]{
		Name:        "allow-destructive",
		Usage:       "confirm destructive steps",
		Destructive: true,
	}
	allowOutOfOrder := console.Option[bool]{
		Name:  "allow-out-of-order",
		Usage: "allow pending versions below applied ones",
	}
	dryRun := console.Option[bool]{
		Name:  "dry-run",
		Usage: "show the plan without applying it",
	}
	stepsArg := console.Arg[int]{
		Name:    "steps",
		Usage:   "number of migrations to roll back",
		Default: 1,
	}
	versionArg := console.Arg[int64]{
		Name:     "version",
		Usage:    "migration version",
		Required: true,
	}
	resolutionArg := console.Arg[migration.Resolution]{
		Name:     "resolution",
		Usage:    "applied or not-applied",
		Required: true,
		Parse:    parseResolution,
	}

	root := console.TypedCommand{
		Name:    "database",
		Summary: "Inspect and migrate the database schema",
		Subcommands: []console.TypedCommand{
			{
				Name:    "status",
				Summary: "Show the migration history",
				Handler: env.handler(func(ctx context.Context, _ console.Values, runner *migration.Runner) (any, error) {
					status, err := runner.Status(ctx)
					if err != nil {
						return nil, err
					}
					return newStatusResult(status), nil
				}),
			},
			{
				Name:    "plan",
				Summary: "Show the pending migration steps",
				Options: []console.OptionDef{allowOutOfOrder},
				Handler: env.handler(func(ctx context.Context, values console.Values, runner *migration.Runner) (any, error) {
					plan, err := runner.Plan(ctx, migration.Up(), planOptions(values, allowOutOfOrder)...)
					if err != nil {
						return nil, err
					}
					return newPlanResult(plan), nil
				}),
			},
			{
				Name:    "migrate",
				Summary: "Plan and apply pending migrations",
				Options: []console.OptionDef{dryRun, allowDestructive, allowOutOfOrder},
				Handler: env.handler(func(ctx context.Context, values console.Values, runner *migration.Runner) (any, error) {
					planOpts := planOptions(values, allowOutOfOrder)
					dry, _ := dryRun.Value(values)
					if dry {
						plan, err := runner.Plan(ctx, migration.Up(), planOpts...)
						if err != nil {
							return nil, err
						}
						return newPlanResult(plan), nil
					}
					applyOpts := make([]migration.Option, 0, 2)
					if destructive, _ := allowDestructive.Value(values); destructive {
						applyOpts = append(applyOpts, migration.AllowDestructive())
					}
					if outOfOrder, _ := allowOutOfOrder.Value(values); outOfOrder {
						applyOpts = append(applyOpts, migration.AllowOutOfOrder())
					}
					var planned []migration.Step
					var completed []migration.CompletedStep
					for {
						plan, err := runner.Plan(ctx, migration.Up(), planOpts...)
						if err != nil {
							return nil, withCompletedVersions(err, completed)
						}
						if planned == nil {
							planned = append([]migration.Step(nil), plan.Steps...)
						}
						report, err := runner.Apply(ctx, plan, applyOpts...)
						completed = append(completed, report.Steps...)
						if err != nil {
							if errors.Is(err, migration.ErrPlanStale) {
								if ctxErr := ctx.Err(); ctxErr != nil {
									return nil, withCompletedVersions(errors.Join(err, ctxErr), completed)
								}
								continue
							}
							return nil, withCompletedVersions(err, completed)
						}
						finalPlan := migration.Plan{Direction: migration.DirectionUp, Steps: planned}
						finalReport := migration.Report{Direction: migration.DirectionUp, Steps: completed}
						return newApplyResult(finalPlan, finalReport), nil
					}
				}),
			},
			{
				Name:    "rollback",
				Summary: "Plan and apply down migrations",
				Args:    []console.ArgDef{stepsArg},
				Options: []console.OptionDef{dryRun, allowDestructive},
				Handler: env.handler(func(ctx context.Context, values console.Values, runner *migration.Runner) (any, error) {
					steps, _ := stepsArg.Value(values)
					plan, err := runner.Plan(ctx, migration.Down(steps))
					if err != nil {
						return nil, err
					}
					if dry, _ := dryRun.Value(values); dry {
						return newPlanResult(plan), nil
					}
					applyOpts := make([]migration.Option, 0, 1)
					if destructive, _ := allowDestructive.Value(values); destructive {
						applyOpts = append(applyOpts, migration.AllowDestructive())
					}
					report, err := runner.Apply(ctx, plan, applyOpts...)
					if err != nil {
						return nil, withCompletedVersions(err, report.Steps)
					}
					return newApplyResult(plan, report), nil
				}),
			},
			{
				Name:    "resolve",
				Summary: "Mark a running migration applied or not applied",
				Args:    []console.ArgDef{versionArg, resolutionArg},
				Handler: env.handler(func(ctx context.Context, values console.Values, runner *migration.Runner) (any, error) {
					version, _ := versionArg.Value(values)
					resolution, _ := resolutionArg.Value(values)
					if err := runner.Resolve(ctx, version, resolution); err != nil {
						return nil, err
					}
					return resolveResult{Version: version, Resolution: string(resolution)}, nil
				}),
			},
		},
	}
	return root, waiter
}

func withCompletedVersions(err error, steps []migration.CompletedStep) error {
	if err == nil || len(steps) == 0 {
		return err
	}
	versions := make([]string, len(steps))
	for index, step := range steps {
		versions[index] = strconv.FormatInt(step.Version, 10)
	}
	return fmt.Errorf("%w (completed versions: %s)", err, strings.Join(versions, ", "))
}

func planOptions(values console.Values, allowOutOfOrder console.Option[bool]) []migration.Option {
	outOfOrder, _ := allowOutOfOrder.Value(values)
	if !outOfOrder {
		return nil
	}
	return []migration.Option{migration.AllowOutOfOrder()}
}

func parseResolution(raw string) (migration.Resolution, error) {
	switch raw {
	case "applied":
		return migration.MarkApplied, nil
	case "not-applied":
		return migration.MarkNotApplied, nil
	default:
		return "", errors.New("resolution must be applied or not-applied")
	}
}

//nolint:govet // fieldalignment: JSON field order is part of the wire format.
type statusEntryResult struct {
	Version    int64      `json:"version"`
	Name       string     `json:"name"`
	Checksum   string     `json:"checksum"`
	State      string     `json:"state"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

type statusResult struct {
	Entries []statusEntryResult `json:"entries"`
}

//nolint:govet // fieldalignment: JSON field order is part of the wire format.
type planStepResult struct {
	Version            int64    `json:"version"`
	Name               string   `json:"name"`
	Direction          string   `json:"direction"`
	File               string   `json:"file"`
	Checksum           string   `json:"checksum"`
	Destructive        bool     `json:"destructive"`
	DestructiveReasons []string `json:"destructive_reasons"`
	NoTransaction      bool     `json:"no_transaction"`
	ForeignKeysOff     bool     `json:"foreign_keys_off"`
	Warnings           []string `json:"warnings"`
}

type planResult struct {
	Direction string           `json:"direction"`
	Steps     []planStepResult `json:"steps"`
}

//nolint:govet // fieldalignment: JSON field order is part of the wire format.
type completedStepResult struct {
	Version   int64  `json:"version"`
	Name      string `json:"name"`
	Direction string `json:"direction"`
	File      string `json:"file"`
}

type applyResult struct {
	Direction      string                `json:"direction"`
	Steps          []planStepResult      `json:"steps"`
	CompletedSteps []completedStepResult `json:"completed_steps"`
}

//nolint:govet // fieldalignment: JSON field order is part of the wire format.
type resolveResult struct {
	Version    int64  `json:"version"`
	Resolution string `json:"resolution"`
}

func newStatusResult(status migration.Status) statusResult {
	entries := make([]statusEntryResult, 0, len(status.Entries))
	for _, entry := range status.Entries {
		item := statusEntryResult{
			Version:   entry.Version,
			Name:      entry.Name,
			Checksum:  entry.Checksum,
			State:     string(entry.State),
			StartedAt: entry.StartedAt.UTC(),
		}
		if !entry.FinishedAt.IsZero() {
			finished := entry.FinishedAt.UTC()
			item.FinishedAt = &finished
		}
		entries = append(entries, item)
	}
	return statusResult{Entries: entries}
}

func newPlanResult(plan migration.Plan) planResult {
	return planResult{Direction: string(plan.Direction), Steps: newPlanSteps(plan.Steps)}
}

func newPlanSteps(steps []migration.Step) []planStepResult {
	out := make([]planStepResult, 0, len(steps))
	for _, step := range steps {
		out = append(out, planStepResult{
			Version:            step.Version,
			Name:               step.Name,
			Direction:          string(step.Direction),
			File:               step.File,
			Checksum:           step.Checksum,
			Destructive:        step.Destructive,
			DestructiveReasons: cloneStrings(step.DestructiveReasons),
			NoTransaction:      step.NoTransaction,
			ForeignKeysOff:     step.ForeignKeysOff,
			Warnings:           cloneStrings(step.Warnings),
		})
	}
	return out
}

func newApplyResult(plan migration.Plan, report migration.Report) applyResult {
	completed := make([]completedStepResult, 0, len(report.Steps))
	for _, step := range report.Steps {
		completed = append(completed, completedStepResult{
			Version:   step.Version,
			Name:      step.Name,
			Direction: string(step.Direction),
			File:      step.File,
		})
	}
	return applyResult{
		Direction:      string(plan.Direction),
		Steps:          newPlanSteps(plan.Steps),
		CompletedSteps: completed,
	}
}

func cloneStrings(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}
