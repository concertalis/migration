package sqltest_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/concertalis/migration"
	"github.com/concertalis/persistence"
)

func TestStatusAndPlanOnEmptyDatabaseWriteNothing(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_create_items.up.sql": "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL);",
		})
		runner := newRunner(t, db, dialect, set)
		status, err := runner.Status(context.Background())
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if len(status.Entries) != 0 {
			t.Fatalf("Status entries = %d, want 0", len(status.Entries))
		}
		plan := mustPlan(t, runner, migration.Up())
		if len(plan.Steps) != 1 || plan.Steps[0].Version != 1 || plan.Steps[0].Direction != migration.DirectionUp {
			t.Fatalf("plan = %+v", plan)
		}
		if got := catalogTableCount(t, db, name); got != 0 {
			t.Fatalf("catalog has %d table(s), want 0", got)
		}
		if tableExists(t, db, name, "concertalis_migrations") {
			t.Fatal("history table was created by Status/Plan")
		}
	})
}

func TestRunnerApplyRollbackAndApplyAgain(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_create_items.up.sql":   "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL);",
			"0001_create_items.down.sql": "DROP TABLE items;",
			"0002_add_note.up.sql":       "ALTER TABLE items ADD COLUMN note TEXT;",
			"0002_add_note.down.sql":     "ALTER TABLE items DROP COLUMN note;",
		})
		runner := newRunner(t, db, dialect, set)
		report := mustApplyUp(t, runner)
		if len(report.Steps) != 2 {
			t.Fatalf("applied steps = %d, want 2", len(report.Steps))
		}
		status, err := runner.Status(context.Background())
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if len(status.Entries) != 2 || status.Entries[0].State != migration.StateApplied || status.Entries[1].FinishedAt.IsZero() {
			t.Fatalf("status = %+v", status)
		}
		if !tableExists(t, db, name, "items") {
			t.Fatal("items table missing after apply")
		}

		// Planning up again has nothing to do, and applying that plan writes nothing.
		again := mustPlan(t, runner, migration.Up())
		if len(again.Steps) != 0 {
			t.Fatalf("second Up plan has %d steps", len(again.Steps))
		}
		report = mustApply(t, runner, again)
		if len(report.Steps) != 0 {
			t.Fatalf("second apply ran %d steps", len(report.Steps))
		}

		down := mustPlan(t, runner, migration.Down(2))
		if len(down.Steps) != 2 || down.Steps[0].Version != 2 || down.Steps[0].Direction != migration.DirectionDown {
			t.Fatalf("down plan = %+v", down)
		}
		if !down.Steps[0].Destructive || len(down.Steps[0].DestructiveReasons) == 0 {
			t.Fatalf("down step is not destructive: %+v", down.Steps[0])
		}
		if _, applyErr := runner.Apply(context.Background(), down); !errors.Is(applyErr, migration.ErrNotConfirmed) {
			t.Fatalf("Apply down without confirmation: %v", applyErr)
		}
		report = mustApply(t, runner, down, migration.AllowDestructive())
		if len(report.Steps) != 2 {
			t.Fatalf("rolled back steps = %d, want 2", len(report.Steps))
		}
		if tableExists(t, db, name, "items") {
			t.Fatal("items table still exists after rollback")
		}
		status, err = runner.Status(context.Background())
		if err != nil {
			t.Fatalf("Status after rollback: %v", err)
		}
		if len(status.Entries) != 0 {
			t.Fatalf("history after rollback = %+v", status.Entries)
		}
		report = mustApplyUp(t, runner)
		if len(report.Steps) != 2 {
			t.Fatalf("re-applied steps = %d, want 2", len(report.Steps))
		}
	})
}

func TestRunnerRefusesEditedFileWithBothChecksums(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		first := makeSet(t, map[string]string{
			"0001_create_items.up.sql": "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL);\r\n",
		})
		runner := newRunner(t, db, dialect, first)
		mustApplyUp(t, runner)
		oldChecksum := first.Migrations()[0].Checksum

		// LF checkout of the same file is not an edit.
		same := makeSet(t, map[string]string{
			"0001_create_items.up.sql": "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL);\n",
		})
		sameRunner := newRunner(t, db, dialect, same)
		if plan := mustPlan(t, sameRunner, migration.Up()); len(plan.Steps) != 0 {
			t.Fatalf("LF checkout planned %d steps", len(plan.Steps))
		}

		edited := makeSet(t, map[string]string{
			"0001_create_items.up.sql": "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL, extra TEXT);",
		})
		newChecksum := edited.Migrations()[0].Checksum
		editedRunner := newRunner(t, db, dialect, edited)
		_, err := editedRunner.Plan(context.Background(), migration.Up())
		if !errors.Is(err, migration.ErrEdited) {
			t.Fatalf("Plan after edit: %v, want ErrEdited", err)
		}
		text := err.Error()
		if !strings.Contains(text, "1") || !strings.Contains(text, oldChecksum) || !strings.Contains(text, newChecksum) {
			t.Fatalf("edited error %q lacks version or both checksums", text)
		}
		var stepErr *migration.StepError
		if !errors.As(err, &stepErr) || stepErr.Version != 1 || stepErr.Direction != migration.DirectionUp {
			t.Fatalf("step error = %+v", stepErr)
		}
		if !strings.Contains(stepErr.File, "0001_create_items.up.sql") {
			t.Fatalf("step error file = %q", stepErr.File)
		}
		if _, applyErr := editedRunner.Apply(context.Background(), migration.Plan{}); applyErr == nil {
			t.Fatal("Apply with empty plan unexpectedly succeeded after edit")
		}
		_ = name
	})
}

func TestRunnerRefusesMissingAndOutOfOrder(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_create_a.up.sql": "CREATE TABLE a (id INTEGER PRIMARY KEY);",
			"0002_create_b.up.sql": "CREATE TABLE b (id INTEGER PRIMARY KEY);",
		})
		runner := newRunner(t, db, dialect, set)
		mustApplyUp(t, runner, migration.AllowDestructive())

		missing := makeSet(t, map[string]string{
			"0002_create_b.up.sql": "CREATE TABLE b (id INTEGER PRIMARY KEY);",
		})
		missingRunner := newRunner(t, db, dialect, missing)
		_, err := missingRunner.Plan(context.Background(), migration.Up())
		if !errors.Is(err, migration.ErrMissing) {
			t.Fatalf("missing file: %v, want ErrMissing", err)
		}
		if !strings.Contains(err.Error(), "1") {
			t.Fatalf("missing error %q lacks version", err)
		}

		// A fresh backend where version 2 is applied first, then version 1 appears.
		freshDB, freshDialect := freshBackend(t, name)
		onlyTwo := makeSet(t, map[string]string{
			"0002_create_b.up.sql": "CREATE TABLE b (id INTEGER PRIMARY KEY);",
		})
		if _, loadErr := migration.Load(
			mapFSWith("migrations/0002_create_b.up.sql", "CREATE TABLE b (id INTEGER PRIMARY KEY);"), "migrations"); loadErr != nil {
			t.Fatalf("Load only two: %v", loadErr)
		}
		twoRunner := newRunner(t, freshDB, freshDialect, onlyTwo)
		mustApplyUp(t, twoRunner)
		both := makeSet(t, map[string]string{
			"0001_create_a.up.sql": "CREATE TABLE a (id INTEGER PRIMARY KEY);",
			"0002_create_b.up.sql": "CREATE TABLE b (id INTEGER PRIMARY KEY);",
		})
		bothRunner := newRunner(t, freshDB, freshDialect, both)
		if _, outErr := bothRunner.Plan(context.Background(), migration.Up()); !errors.Is(outErr, migration.ErrOutOfOrder) {
			t.Fatalf("out-of-order Plan: %v, want ErrOutOfOrder", outErr)
		}
		allowed := mustPlan(t, bothRunner, migration.Up(), migration.AllowOutOfOrder())
		if len(allowed.Steps) != 1 || allowed.Steps[0].Version != 1 {
			t.Fatalf("out-of-order allowed plan = %+v", allowed)
		}
		report := mustApply(t, bothRunner, allowed, migration.AllowOutOfOrder())
		if len(report.Steps) != 1 {
			t.Fatalf("out-of-order apply steps = %d", len(report.Steps))
		}
		_ = name
	})
}

func TestRunnerRefusesMissingDownFile(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_create_items.up.sql": "CREATE TABLE items (id INTEGER PRIMARY KEY);",
		})
		runner := newRunner(t, db, dialect, set)
		mustApplyUp(t, runner)
		_, err := runner.Plan(context.Background(), migration.Down(1))
		if !errors.Is(err, migration.ErrNoDown) {
			t.Fatalf("Plan down: %v, want ErrNoDown", err)
		}
		text := err.Error()
		if !strings.Contains(text, "1") || !strings.Contains(text, "0001_create_items") || !strings.Contains(text, "down") {
			t.Fatalf("no-down error %q lacks version, file or direction", text)
		}
		_ = name
	})
}

func TestRunnerAppliesScriptStartingWithByteOrderMark(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_bom.up.sql": "\ufeffCREATE TABLE bom_table (id INTEGER PRIMARY KEY);",
		})
		runner := newRunner(t, db, dialect, set)
		report := mustApplyUp(t, runner)
		if len(report.Steps) != 1 {
			t.Fatalf("applied steps = %+v", report.Steps)
		}
		if !tableExists(t, db, name, "bom_table") {
			t.Fatal("bom_table missing after apply")
		}
	})
}

func TestRunnerApplyAlreadySatisfiedPlanSucceedsNoOp(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_create_a.up.sql": "CREATE TABLE a (id INTEGER PRIMARY KEY);",
			"0002_create_b.up.sql": "CREATE TABLE b (id INTEGER PRIMARY KEY);",
		})
		runner := newRunner(t, db, dialect, set)
		planA := mustPlan(t, runner, migration.Up())
		planB := mustPlan(t, runner, migration.Up())
		if _, err := runner.Apply(context.Background(), planA); err != nil {
			t.Fatalf("first Apply: %v", err)
		}
		report, err := runner.Apply(context.Background(), planB)
		if err != nil {
			t.Fatalf("second Apply of already satisfied plan: %v", err)
		}
		if len(report.Steps) != 0 {
			t.Fatalf("second Apply report = %+v, want no completed steps", report.Steps)
		}
		status, statusErr := runner.Status(context.Background())
		if statusErr != nil {
			t.Fatalf("Status: %v", statusErr)
		}
		if len(status.Entries) != 2 {
			t.Fatalf("history = %+v", status.Entries)
		}
		_ = name
	})
}

func TestRunnerFailedScriptRollsBackStepOnly(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_create_base.up.sql": "CREATE TABLE base (id INTEGER PRIMARY KEY);",
			"0002_fail_halfway.up.sql": "CREATE TABLE half (id INTEGER PRIMARY KEY);\n" +
				"INSERT INTO missing_table (id) VALUES (1);",
		})
		runner := newRunner(t, db, dialect, set)
		plan := mustPlan(t, runner, migration.Up())
		report, err := runner.Apply(context.Background(), plan)
		if err == nil {
			t.Fatal("Apply succeeded, want failure")
		}
		if len(report.Steps) != 1 || report.Steps[0].Version != 1 {
			t.Fatalf("report = %+v, want version 1 completed", report)
		}
		var stepErr *migration.StepError
		if !errors.As(err, &stepErr) {
			t.Fatalf("error = %v, want *StepError", err)
		}
		if stepErr.Version != 2 || stepErr.Direction != migration.DirectionUp || !strings.Contains(stepErr.File, "0002_fail_halfway.up.sql") {
			t.Fatalf("step error = %+v", stepErr)
		}
		if stepErr.Unwrap() == nil {
			t.Fatal("step error does not unwrap to the driver error")
		}
		if !tableExists(t, db, name, "base") {
			t.Fatal("earlier step table missing")
		}
		if tableExists(t, db, name, "half") {
			t.Fatal("failed script left its first table behind")
		}
		status, err := runner.Status(context.Background())
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if len(status.Entries) != 1 || status.Entries[0].Version != 1 {
			t.Fatalf("history = %+v, want only version 1", status.Entries)
		}
	})
}

func TestRunnerRefusesCommitInNormalScript(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		variants := []struct {
			version string
			script  string
		}{
			{"0001_commit_only", "CREATE TABLE committed (id INTEGER);\nCOMMIT;"},
			{"0002_commit_begin", "CREATE TABLE committed_begin (id INTEGER);\nCOMMIT;\nBEGIN;"},
		}
		for _, variant := range variants {
			set := makeSet(t, map[string]string{
				variant.version + ".up.sql": variant.script,
			})
			runner := newRunner(t, db, dialect, set)
			plan := mustPlan(t, runner, migration.Up())
			_, err := runner.Apply(context.Background(), plan)
			if err == nil {
				t.Fatalf("%s: Apply succeeded, want an error", variant.version)
			}
			if !strings.Contains(err.Error(), "part of the script may already be saved") {
				t.Fatalf("%s: error %q does not warn about saved work", variant.version, err)
			}
			status, statusErr := runner.Status(context.Background())
			if statusErr != nil {
				t.Fatalf("Status: %v", statusErr)
			}
			for _, entry := range status.Entries {
				if entry.State == migration.StateApplied {
					t.Fatalf("%s: history has an applied row: %+v", variant.version, entry)
				}
			}
			_ = name
		}
	})
}

func TestRunnerFailureMessagesSayWhetherStepWasUndone(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		cases := []struct {
			name   string
			script string
			undone bool
		}{
			{
				name:   "typo",
				script: "CREATE TABLE typo_table (id INTEGER);\nINSERT INTO missing_table (id) VALUES (1);",
				undone: true,
			},
			{
				name:   "commit",
				script: "CREATE TABLE committed (id INTEGER);\nCOMMIT;",
			},
			{
				name:   "commit_begin",
				script: "CREATE TABLE committed_begin (id INTEGER);\nCOMMIT;\nBEGIN;",
			},
			{
				name:   "commit_then_fail",
				script: "CREATE TABLE committed_fail (id INTEGER);\nCOMMIT;\nINSERT INTO missing_table (id) VALUES (1);",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				files := map[string]string{"0001_case.up.sql": tc.script}
				caseSet := makeSet(t, files)
				caseRunner := newRunner(t, db, dialect, caseSet)
				plan := mustPlan(t, caseRunner, migration.Up())
				_, err := caseRunner.Apply(context.Background(), plan)
				if err == nil {
					t.Fatal("Apply succeeded, want failure")
				}
				text := err.Error()
				const warn = "part of the script may already be saved"
				if tc.undone {
					if strings.Contains(text, warn) {
						t.Fatalf("undone step error %q still warns about saved work", text)
					}
					if !strings.Contains(text, "undone") {
						t.Fatalf("undone step error %q does not say it was undone", text)
					}
				} else if !strings.Contains(text, warn) {
					t.Fatalf("error %q does not warn that part of the script may be saved", text)
				}
			})
		}
		_ = name
	})
}

func TestRunnerRefusesDestructiveWithoutConfirmationBeforeAnyStep(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_harmless.up.sql":    "CREATE TABLE harmless (id INTEGER PRIMARY KEY);",
			"0002_destructive.up.sql": "-- migration: destructive\nALTER TABLE harmless ADD COLUMN extra TEXT;",
		})
		runner := newRunner(t, db, dialect, set)
		plan := mustPlan(t, runner, migration.Up())
		if len(plan.Steps) != 2 {
			t.Fatalf("plan steps = %d", len(plan.Steps))
		}
		if plan.Steps[0].Destructive {
			t.Fatalf("first step marked destructive: %+v", plan.Steps[0])
		}
		if !plan.Steps[1].Destructive || !containsString(plan.Steps[1].DestructiveReasons, "migration: destructive directive") {
			t.Fatalf("second step reasons = %+v", plan.Steps[1].DestructiveReasons)
		}
		report, err := runner.Apply(context.Background(), plan)
		if !errors.Is(err, migration.ErrNotConfirmed) {
			t.Fatalf("Apply: %v, want ErrNotConfirmed", err)
		}
		if len(report.Steps) != 0 {
			t.Fatalf("report lists %d steps, want none", len(report.Steps))
		}
		if tableExists(t, db, name, "harmless") {
			t.Fatal("harmless step before the destructive one ran")
		}
		status, statusErr := runner.Status(context.Background())
		if statusErr != nil {
			t.Fatalf("Status: %v", statusErr)
		}
		if len(status.Entries) != 0 {
			t.Fatalf("history has entries: %+v", status.Entries)
		}
		report = mustApply(t, runner, plan, migration.AllowDestructive())
		if len(report.Steps) != 2 {
			t.Fatalf("confirmed apply steps = %d", len(report.Steps))
		}
	})
}

func TestRunnerStalePlanChangesNothing(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_create_a.up.sql": "CREATE TABLE a (id INTEGER PRIMARY KEY);",
			"0002_create_b.up.sql": "CREATE TABLE b (id INTEGER PRIMARY KEY);",
		})
		runner := newRunner(t, db, dialect, set)
		oldPlan := mustPlan(t, runner, migration.Up())
		firstPlan := mustPlan(t, runner, migration.UpTo(1))
		mustApply(t, runner, firstPlan)
		report, err := runner.Apply(context.Background(), oldPlan)
		if !errors.Is(err, migration.ErrPlanStale) {
			t.Fatalf("Apply stale plan: %v, want ErrPlanStale", err)
		}
		if len(report.Steps) != 0 {
			t.Fatalf("stale apply report = %+v", report)
		}
		if tableExists(t, db, name, "b") {
			t.Fatal("stale plan applied version 2")
		}
		status, statusErr := runner.Status(context.Background())
		if statusErr != nil {
			t.Fatalf("Status: %v", statusErr)
		}
		if len(status.Entries) != 1 || status.Entries[0].Version != 1 {
			t.Fatalf("history = %+v", status.Entries)
		}
	})
}

func TestUnfinishedErrorExplainsAnotherProcess(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_fail.up.sql": "-- migration: no-transaction\nINSERT INTO missing_table (id) VALUES (1);",
		})
		runner := newRunner(t, db, dialect, set)
		plan := mustPlan(t, runner, migration.Up())
		if _, err := runner.Apply(context.Background(), plan); err == nil {
			t.Fatal("failing no-transaction step succeeded")
		}
		second := newRunner(t, db, dialect, set)
		_, err := second.Plan(context.Background(), migration.Up())
		if !errors.Is(err, migration.ErrUnfinished) {
			t.Fatalf("Plan while running: %v, want ErrUnfinished", err)
		}
		text := err.Error()
		for _, want := range []string{"another process", "check", "Resolve"} {
			if !strings.Contains(text, want) {
				t.Fatalf("unfinished error %q does not mention %q", text, want)
			}
		}
		_ = name
	})
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if strings.Contains(value, want) {
			return true
		}
	}
	return false
}
