package sqltest_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/concertalis/console"
	"github.com/concertalis/migration"
	"github.com/concertalis/migration/command"
	checkdb "github.com/concertalis/migration/internal/sqltest"
	"github.com/concertalis/persistence"
)

//nolint:govet // fieldalignment: JSON field order is part of the wire format.
type commandEnvelope struct {
	SchemaVersion int             `json:"schema_version"`
	OK            bool            `json:"ok"`
	ExitCode      int             `json:"exit_code"`
	Command       []string        `json:"command"`
	Data          json.RawMessage `json:"data"`
	Error         string          `json:"error,omitempty"`
}

func newDatabaseCommand(
	t *testing.T,
	db *sql.DB,
	dialect persistence.Dialect,
	set *migration.Set,
	opts ...command.Option,
) (console.TypedCommand, *command.Waiter, *atomic.Int32) {
	t.Helper()
	var opens atomic.Int32
	open := func(ctx context.Context, runnerOpts ...migration.Option) (*migration.Runner, error) {
		opens.Add(1)
		return migration.New(db, dialect, set, runnerOpts...)
	}
	root, waiter := command.Database(open, opts...)
	return root, waiter, &opens
}

func runDatabaseCommand(t *testing.T, root console.TypedCommand, argv ...string) (console.Result, commandEnvelope, string) {
	t.Helper()
	return runDatabaseCommandContext(t, context.Background(), root, argv...)
}

func runDatabaseCommandContext(t *testing.T, ctx context.Context, root console.TypedCommand, argv ...string) (console.Result, commandEnvelope, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	result := console.Run(ctx, root, argv, console.RunOptions{
		Mode:   console.Machine,
		Format: console.FormatJSON,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	var envelope commandEnvelope
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		return result, commandEnvelope{}, ""
	}
	return result, envelope, stdout.String()
}

//nolint:govet // fieldalignment: JSON field order is part of the wire format.
type commandPlanStep struct {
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

type commandPlanResult struct {
	Direction string            `json:"direction"`
	Steps     []commandPlanStep `json:"steps"`
}

//nolint:govet // fieldalignment: JSON field order is part of the wire format.
type commandCompletedStep struct {
	Version   int64  `json:"version"`
	Name      string `json:"name"`
	Direction string `json:"direction"`
	File      string `json:"file"`
}

type commandApplyResult struct {
	Direction      string                 `json:"direction"`
	Steps          []commandPlanStep      `json:"steps"`
	CompletedSteps []commandCompletedStep `json:"completed_steps"`
}

type commandStatusResult struct {
	Entries []map[string]any `json:"entries"`
}

//nolint:govet // fieldalignment: JSON field order is part of the wire format.
type commandResolveResult struct {
	Version    int64  `json:"version"`
	Resolution string `json:"resolution"`
}

func TestCommandPlanStatusMigrateRollbackJSON(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_create_items.up.sql":   "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL);",
			"0001_create_items.down.sql": "DROP TABLE items;",
			"0002_add_note.up.sql":       "ALTER TABLE items ADD COLUMN note TEXT;",
			"0002_add_note.down.sql":     "ALTER TABLE items DROP COLUMN note;",
		})
		root, waiter, opens := newDatabaseCommand(t, db, dialect, set)

		result, envelope, _ := runDatabaseCommand(t, root, "status")
		if !result.OK() || !envelope.OK {
			t.Fatalf("status failed: %+v, envelope %+v", result, envelope)
		}
		if envelope.ExitCode != 0 {
			t.Fatalf("status exit = %d", envelope.ExitCode)
		}
		var status commandStatusResult
		if err := json.Unmarshal(envelope.Data, &status); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if len(status.Entries) != 0 {
			t.Fatalf("empty status entries = %+v", status.Entries)
		}
		if got := catalogTableCount(t, db, name); got != 0 {
			t.Fatalf("status created %d table(s)", got)
		}
		if opens.Load() != 1 {
			t.Fatalf("status opener calls = %d, want 1", opens.Load())
		}

		result, planEnvelope, planRaw := runDatabaseCommand(t, root, "plan")
		if !result.OK() {
			t.Fatalf("plan failed: %+v", result)
		}
		var plan commandPlanResult
		if err := json.Unmarshal(planEnvelope.Data, &plan); err != nil {
			t.Fatalf("decode plan: %v", err)
		}
		if plan.Direction != "up" || len(plan.Steps) != 2 {
			t.Fatalf("plan = %+v", plan)
		}
		if plan.Steps[0].Version != 1 || plan.Steps[0].Name != "create_items" ||
			plan.Steps[0].File != "migrations/0001_create_items.up.sql" || plan.Steps[0].Checksum == "" ||
			plan.Steps[0].Destructive || plan.Steps[0].DestructiveReasons == nil || plan.Steps[0].Warnings == nil {
			t.Fatalf("first plan step = %+v", plan.Steps[0])
		}
		if got := catalogTableCount(t, db, name); got != 0 {
			t.Fatalf("plan created %d table(s)", got)
		}
		for _, forbidden := range []string{"CREATE TABLE", "ALTER TABLE", "DROP TABLE", "PRAGMA"} {
			if bytes.Contains([]byte(planRaw), []byte(forbidden)) {
				t.Fatalf("plan JSON contains SQL text %q: %s", forbidden, planRaw)
			}
		}

		result, dryEnvelope, dryRaw := runDatabaseCommand(t, root, "migrate", "--dry-run")
		if !result.OK() {
			t.Fatalf("migrate --dry-run failed: %+v", result)
		}
		if string(dryEnvelope.Data) != string(planEnvelope.Data) {
			t.Fatalf("dry-run data = %s, want plan data = %s", dryEnvelope.Data, planEnvelope.Data)
		}
		for _, forbidden := range []string{"CREATE TABLE", "ALTER TABLE", "DROP TABLE", "PRAGMA"} {
			if bytes.Contains([]byte(dryRaw), []byte(forbidden)) {
				t.Fatalf("dry-run JSON contains SQL text %q: %s", forbidden, dryRaw)
			}
		}
		if got := catalogTableCount(t, db, name); got != 0 {
			t.Fatalf("migrate --dry-run created %d table(s)", got)
		}

		result, migrateEnvelope, migrateRaw := runDatabaseCommand(t, root, "migrate")
		if !result.OK() {
			t.Fatalf("migrate failed: %+v", result)
		}
		var applied commandApplyResult
		if err := json.Unmarshal(migrateEnvelope.Data, &applied); err != nil {
			t.Fatalf("decode migrate: %v", err)
		}
		if applied.Direction != "up" || len(applied.Steps) != 2 || len(applied.CompletedSteps) != 2 {
			t.Fatalf("migrate result = %+v", applied)
		}
		if applied.CompletedSteps[1].Version != 2 || applied.CompletedSteps[1].File != "migrations/0002_add_note.up.sql" {
			t.Fatalf("migrate completed = %+v", applied.CompletedSteps)
		}
		for _, forbidden := range []string{"CREATE TABLE", "ALTER TABLE", "DROP TABLE", "PRAGMA"} {
			if bytes.Contains([]byte(migrateRaw), []byte(forbidden)) {
				t.Fatalf("migrate JSON contains SQL text %q: %s", forbidden, migrateRaw)
			}
		}
		if !tableExists(t, db, name, "items") {
			t.Fatal("items table missing after migrate")
		}

		result, envelope, _ = runDatabaseCommand(t, root, "status")
		if !result.OK() {
			t.Fatalf("status after migrate failed: %+v", result)
		}
		if err := json.Unmarshal(envelope.Data, &status); err != nil {
			t.Fatalf("decode status after migrate: %v", err)
		}
		if len(status.Entries) != 2 {
			t.Fatalf("status after migrate entries = %+v", status.Entries)
		}
		for _, key := range []string{"version", "name", "checksum", "state", "started_at", "finished_at"} {
			if _, ok := status.Entries[0][key]; !ok {
				t.Fatalf("status entry missing %q: %+v", key, status.Entries[0])
			}
		}
		if status.Entries[0]["state"] != "applied" || status.Entries[0]["finished_at"] == nil {
			t.Fatalf("applied status entry = %+v", status.Entries[0])
		}

		result, envelope, _ = runDatabaseCommand(t, root, "rollback", "--allow-destructive", "--authorize")
		if !result.OK() {
			t.Fatalf("rollback failed: %+v", result)
		}
		var rolledBack commandApplyResult
		if err := json.Unmarshal(envelope.Data, &rolledBack); err != nil {
			t.Fatalf("decode rollback: %v", err)
		}
		if rolledBack.Direction != "down" || len(rolledBack.Steps) != 1 ||
			rolledBack.Steps[0].Version != 2 || len(rolledBack.CompletedSteps) != 1 {
			t.Fatalf("default rollback result = %+v", rolledBack)
		}

		result, envelope, _ = runDatabaseCommand(t, root, "rollback", "1", "--allow-destructive", "--authorize")
		if !result.OK() {
			t.Fatalf("second rollback failed: %+v", result)
		}
		if err := json.Unmarshal(envelope.Data, &rolledBack); err != nil {
			t.Fatalf("decode second rollback: %v", err)
		}
		if rolledBack.Direction != "down" || len(rolledBack.Steps) != 1 || rolledBack.Steps[0].Version != 1 {
			t.Fatalf("second rollback result = %+v", rolledBack)
		}
		if tableExists(t, db, name, "items") {
			t.Fatal("items table still exists after rollback")
		}

		result, envelope, _ = runDatabaseCommand(t, root, "status")
		if !result.OK() {
			t.Fatalf("status after rollback failed: %+v", result)
		}
		if err := json.Unmarshal(envelope.Data, &status); err != nil {
			t.Fatalf("decode status after rollback: %v", err)
		}
		if len(status.Entries) != 0 {
			t.Fatalf("status after rollback entries = %+v", status.Entries)
		}

		result, _, _ = runDatabaseCommand(t, root, "migrate")
		if !result.OK() {
			t.Fatalf("re-migrate failed: %+v", result)
		}
		if !tableExists(t, db, name, "items") {
			t.Fatal("items table missing after re-migrate")
		}
		waiter.Wait()
	})
}

func TestCommandRollbackDryRunNeedsNoAuthorization(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_create_items.up.sql":   "CREATE TABLE items (id INTEGER PRIMARY KEY);",
			"0001_create_items.down.sql": "DROP TABLE items;",
			"0002_add_note.up.sql":       "ALTER TABLE items ADD COLUMN note TEXT;",
			"0002_add_note.down.sql":     "ALTER TABLE items DROP COLUMN note;",
		})
		root, waiter, _ := newDatabaseCommand(t, db, dialect, set)
		result, _, _ := runDatabaseCommand(t, root, "migrate")
		if !result.OK() {
			t.Fatalf("migrate failed: %+v", result)
		}
		result, envelope, raw := runDatabaseCommand(t, root, "rollback", "--dry-run")
		if !result.OK() || !envelope.OK {
			t.Fatalf("rollback --dry-run failed: %+v, envelope %+v", result, envelope)
		}
		var plan commandPlanResult
		if err := json.Unmarshal(envelope.Data, &plan); err != nil {
			t.Fatalf("decode rollback dry-run: %v", err)
		}
		if plan.Direction != "down" || len(plan.Steps) != 1 || plan.Steps[0].Version != 2 {
			t.Fatalf("rollback --dry-run data = %+v", plan)
		}
		if !plan.Steps[0].Destructive {
			t.Fatalf("rollback --dry-run step is not destructive: %+v", plan.Steps[0])
		}
		if strings.Contains(raw, "completed_steps") {
			t.Fatalf("rollback --dry-run data is not plan data: %s", raw)
		}
		result, envelope, _ = runDatabaseCommand(t, root, "rollback", "2", "--dry-run")
		if !result.OK() {
			t.Fatalf("rollback 2 --dry-run failed: %+v", result)
		}
		if err := json.Unmarshal(envelope.Data, &plan); err != nil {
			t.Fatalf("decode rollback 2 dry-run: %v", err)
		}
		if len(plan.Steps) != 2 || plan.Steps[0].Version != 2 || plan.Steps[1].Version != 1 {
			t.Fatalf("rollback 2 --dry-run steps = %+v", plan.Steps)
		}
		status, statusErr := newRunner(t, db, dialect, set).Status(context.Background())
		if statusErr != nil {
			t.Fatalf("Status: %v", statusErr)
		}
		if len(status.Entries) != 2 {
			t.Fatalf("rollback --dry-run changed history: %+v", status.Entries)
		}
		waiter.Wait()
	})
}

func TestCommandMigrateFailureListsFinishedVersions(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_good.up.sql": "CREATE TABLE good (id INTEGER PRIMARY KEY);",
			"0002_fail.up.sql": "INSERT INTO missing_table (id) VALUES (1);",
		})
		root, waiter, _ := newDatabaseCommand(t, db, dialect, set)
		result, envelope, _ := runDatabaseCommand(t, root, "migrate")
		if result.OK() {
			t.Fatal("failing migrate succeeded")
		}
		text := envelope.Error
		if text == "" {
			text = result.Err.Error()
		}
		if !strings.Contains(text, "completed versions: 1") {
			t.Fatalf("migrate error %q does not list finished version 1", text)
		}
		status, statusErr := newRunner(t, db, dialect, set).Status(context.Background())
		if statusErr != nil {
			t.Fatalf("Status: %v", statusErr)
		}
		if len(status.Entries) != 1 || status.Entries[0].Version != 1 {
			t.Fatalf("history = %+v", status.Entries)
		}
		waiter.Wait()
	})
}

func TestCommandConcurrentMigrateAllSucceedEachStepOnce(t *testing.T) {
	//nolint:govet // fieldalignment: small test table.
	scenarios := []struct {
		name string
		open func(*testing.T, execHook, func(string)) (*sql.DB, *sql.DB, persistence.Dialect)
	}{
		{name: "sqlite", open: openHookedSQLiteWith},
		{name: "postgres", open: openHookedPostgresWith},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			set := makeSet(t, map[string]string{
				"0001_log.up.sql": "CREATE TABLE applied_log (name TEXT NOT NULL);\nINSERT INTO applied_log (name) VALUES ('0001');",
				"0002_log.up.sql": "INSERT INTO applied_log (name) VALUES ('0002');",
				"0003_log.up.sql": "INSERT INTO applied_log (name) VALUES ('0003');",
			})
			var hookOnce sync.Once
			var hookErr error
			var normalRunner *migration.Runner
			afterQueryClose := func(query string) {
				if !strings.Contains(query, "SELECT version, name, checksum") {
					return
				}
				hookOnce.Do(func() {
					plan, err := normalRunner.Plan(context.Background(), migration.UpTo(2))
					if err != nil {
						hookErr = err
						return
					}
					if _, err := normalRunner.Apply(context.Background(), plan); err != nil {
						hookErr = err
					}
				})
			}
			hookedDB, normalDB, dialect := scenario.open(t, nil, afterQueryClose)
			normalRunner = newRunner(t, normalDB, dialect, set)
			mustApply(t, normalRunner, mustPlan(t, normalRunner, migration.UpTo(1)))

			root, waiter, _ := newDatabaseCommand(t, hookedDB, dialect, set)
			const commands = 5
			start := make(chan struct{})
			type outcome struct {
				result console.Result
				env    commandEnvelope
			}
			outcomes := make(chan outcome, commands)
			var wg sync.WaitGroup
			for range commands {
				wg.Go(func() {
					<-start
					result, env, _ := runDatabaseCommand(t, root, "migrate")
					outcomes <- outcome{result: result, env: env}
				})
			}
			close(start)
			wg.Wait()
			close(outcomes)
			if hookErr != nil {
				t.Fatalf("hook applying version 2: %v", hookErr)
			}
			for outcome := range outcomes {
				if !outcome.result.OK() || !outcome.env.OK {
					t.Fatalf("concurrent migrate failed: result %+v envelope %+v", outcome.result, outcome.env)
				}
			}
			if got := scalarInt(t, normalDB, "SELECT count(*) FROM applied_log"); got != 3 {
				t.Fatalf("applied_log rows = %d, want 3", got)
			}
			if got := scalarInt(t, normalDB, "SELECT count(DISTINCT name) FROM applied_log"); got != 3 {
				t.Fatalf("applied_log distinct names = %d, want 3", got)
			}
			status, statusErr := normalRunner.Status(context.Background())
			if statusErr != nil {
				t.Fatalf("Status: %v", statusErr)
			}
			if len(status.Entries) != 3 {
				t.Fatalf("history entries = %d, want 3", len(status.Entries))
			}
			waiter.Wait()
		})
	}
}

func TestCommandOptionsReachRunner(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_create.up.sql": "CREATE TABLE option_items (id INTEGER PRIMARY KEY);",
		})
		root, waiter, _ := newDatabaseCommand(t, db, dialect, set,
			command.WithTable("custom_migrations"),
			command.WithLockTimeout(250*time.Millisecond),
		)
		result, _, _ := runDatabaseCommand(t, root, "migrate")
		if !result.OK() {
			t.Fatalf("migrate with options failed: %+v", result)
		}
		if !tableExists(t, db, name, "custom_migrations") {
			t.Fatal("custom history table missing")
		}
		if tableExists(t, db, name, "concertalis_migrations") {
			t.Fatal("default history table exists despite WithTable")
		}
		waiter.Wait()
	})
}

func TestCommandResolveJSON(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_fail.up.sql": "-- migration: no-transaction\nINSERT INTO missing_table (id) VALUES (1);",
		})
		root, waiter, _ := newDatabaseCommand(t, db, dialect, set)

		result, _, _ := runDatabaseCommand(t, root, "migrate")
		if result.OK() {
			t.Fatal("failing no-transaction migrate succeeded")
		}
		result, envelope, _ := runDatabaseCommand(t, root, "status")
		if !result.OK() {
			t.Fatalf("status after failed migrate: %+v", result)
		}
		var status commandStatusResult
		if err := json.Unmarshal(envelope.Data, &status); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if len(status.Entries) != 1 || status.Entries[0]["state"] != "running" {
			t.Fatalf("status after failed migrate = %+v", status.Entries)
		}

		result, envelope, _ = runDatabaseCommand(t, root, "resolve", "1", "not-applied")
		if !result.OK() {
			t.Fatalf("resolve not-applied failed: %+v", result)
		}
		var resolved commandResolveResult
		if err := json.Unmarshal(envelope.Data, &resolved); err != nil {
			t.Fatalf("decode resolve: %v", err)
		}
		if resolved.Version != 1 || resolved.Resolution != "not_applied" {
			t.Fatalf("resolve not-applied result = %+v", resolved)
		}
		result, envelope, _ = runDatabaseCommand(t, root, "status")
		if !result.OK() {
			t.Fatalf("status after not-applied: %+v", result)
		}
		if err := json.Unmarshal(envelope.Data, &status); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if len(status.Entries) != 0 {
			t.Fatalf("status after not-applied = %+v", status.Entries)
		}

		result, _, _ = runDatabaseCommand(t, root, "migrate")
		if result.OK() {
			t.Fatal("second failing migrate succeeded")
		}
		result, envelope, _ = runDatabaseCommand(t, root, "resolve", "1", "applied")
		if !result.OK() {
			t.Fatalf("resolve applied failed: %+v", result)
		}
		if err := json.Unmarshal(envelope.Data, &resolved); err != nil {
			t.Fatalf("decode resolve applied: %v", err)
		}
		if resolved.Version != 1 || resolved.Resolution != "applied" {
			t.Fatalf("resolve applied result = %+v", resolved)
		}
		result, envelope, _ = runDatabaseCommand(t, root, "status")
		if !result.OK() {
			t.Fatalf("status after applied: %+v", result)
		}
		if err := json.Unmarshal(envelope.Data, &status); err != nil {
			t.Fatalf("decode status after applied: %v", err)
		}
		if len(status.Entries) != 1 || status.Entries[0]["state"] != "applied" {
			t.Fatalf("status after resolve applied = %+v", status.Entries)
		}
		waiter.Wait()
	})
}

func TestCommandCancelDuringStepWaits(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_long.up.sql": longStepSQL(name, 2),
		})
		opened := make(chan struct{}, 1)
		open := func(ctx context.Context, runnerOpts ...migration.Option) (*migration.Runner, error) {
			runner, err := migration.New(db, dialect, set, runnerOpts...)
			select {
			case opened <- struct{}{}:
			default:
			}
			return runner, err
		}
		root, waiter := command.Database(open)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan console.Result, 1)
		go func() {
			result, _, _ := runDatabaseCommandContext(t, ctx, root, "migrate")
			done <- result
		}()
		select {
		case <-opened:
		case <-time.After(5 * time.Second):
			t.Fatal("opener was not called")
		}
		time.Sleep(250 * time.Millisecond)
		start := time.Now()
		cancel()
		var result console.Result
		select {
		case result = <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("console.Run did not return after cancellation")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("console.Run returned after %s", elapsed)
		}
		if result.OK() {
			t.Fatal("cancelled command succeeded")
		}
		if !errors.Is(result.Err, context.Canceled) {
			t.Fatalf("result error = %v, want context.Canceled", result.Err)
		}
		waiter.Wait()
		status, statusErr := newRunner(t, db, dialect, set).Status(context.Background())
		if statusErr != nil {
			t.Fatalf("Status after Wait: %v", statusErr)
		}
		for _, entry := range status.Entries {
			if entry.State == migration.StateRunning {
				t.Fatalf("running row left after Wait: %+v", entry)
			}
		}
		if err := checkdb.Pinger(context.Background(), db); err != nil {
			t.Fatalf("pool unusable after Wait: %v", err)
		}
	})
}
