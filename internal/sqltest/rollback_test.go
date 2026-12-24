package sqltest_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/concertalis/migration"
	"github.com/concertalis/persistence"
)

func numberedSet(t *testing.T, count int) *migration.Set {
	t.Helper()
	files := make(map[string]string, count*2)
	for i := 1; i <= count; i++ {
		files[fmt.Sprintf("%04d_t%d.up.sql", i, i)] = fmt.Sprintf("CREATE TABLE t%d (id INTEGER PRIMARY KEY);", i)
		files[fmt.Sprintf("%04d_t%d.down.sql", i, i)] = fmt.Sprintf("DROP TABLE t%d;", i)
	}
	return makeSet(t, files)
}

func applyVersions(t *testing.T, runner *migration.Runner, upTo int64) {
	t.Helper()
	mustApply(t, runner, mustPlan(t, runner, migration.UpTo(upTo)), migration.AllowDestructive())
}

func TestRollbackPartialDownTwoOfFour(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := numberedSet(t, 4)
		runner := newRunner(t, db, dialect, set)
		applyVersions(t, runner, 4)

		plan := mustPlan(t, runner, migration.Down(2))
		if len(plan.Steps) != 2 || plan.Steps[0].Version != 4 || plan.Steps[1].Version != 3 {
			t.Fatalf("Down(2) plan = %+v", plan.Steps)
		}
		report := mustApply(t, runner, plan, migration.AllowDestructive())
		if len(report.Steps) != 2 || report.Steps[0].Version != 4 || report.Steps[1].Version != 3 {
			t.Fatalf("Report = %+v, want versions 4 then 3", report.Steps)
		}
		status, err := runner.Status(context.Background())
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if len(status.Entries) != 2 || status.Entries[0].Version != 1 || status.Entries[1].Version != 2 {
			t.Fatalf("history after Down(2) = %+v", status.Entries)
		}
		if tableExists(t, db, name, "t3") || tableExists(t, db, name, "t4") {
			t.Fatal("rolled-back tables still exist")
		}
		if !tableExists(t, db, name, "t1") || !tableExists(t, db, name, "t2") {
			t.Fatal("remaining tables were affected")
		}
	})
}

func TestRollbackPartialDownThreeOfFive(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := numberedSet(t, 5)
		runner := newRunner(t, db, dialect, set)
		applyVersions(t, runner, 5)

		plan := mustPlan(t, runner, migration.Down(3))
		if len(plan.Steps) != 3 || plan.Steps[0].Version != 5 || plan.Steps[1].Version != 4 || plan.Steps[2].Version != 3 {
			t.Fatalf("Down(3) plan = %+v", plan.Steps)
		}
		report := mustApply(t, runner, plan, migration.AllowDestructive())
		if len(report.Steps) != 3 || report.Steps[2].Version != 3 {
			t.Fatalf("Report = %+v", report.Steps)
		}
		status, err := runner.Status(context.Background())
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if len(status.Entries) != 2 || status.Entries[0].Version != 1 || status.Entries[1].Version != 2 {
			t.Fatalf("history after Down(3) = %+v", status.Entries)
		}
	})
}

func TestRollbackSecondDownOnePlanIsStale(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := numberedSet(t, 4)
		runner := newRunner(t, db, dialect, set)
		applyVersions(t, runner, 4)

		planA := mustPlan(t, runner, migration.Down(1))
		planB := mustPlan(t, runner, migration.Down(1))
		mustApply(t, runner, planA, migration.AllowDestructive())

		report, err := runner.Apply(context.Background(), planB, migration.AllowDestructive())
		if !errors.Is(err, migration.ErrPlanStale) {
			t.Fatalf("second Down(1): %v, want ErrPlanStale", err)
		}
		if len(report.Steps) != 0 {
			t.Fatalf("stale report = %+v", report)
		}
		if tableExists(t, db, name, "t3") != true {
			t.Fatal("stale Down(1) rolled back version 3")
		}
		status, statusErr := runner.Status(context.Background())
		if statusErr != nil {
			t.Fatalf("Status: %v", statusErr)
		}
		if len(status.Entries) != 3 || status.Entries[2].Version != 3 {
			t.Fatalf("history after stale Down(1) = %+v", status.Entries)
		}
	})
}

func TestRollbackLongPlanStaleWhenHistoryChanged(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		t.Run("other rolled back", func(t *testing.T) {
			freshDB, freshDialect := freshBackend(t, name)
			set := numberedSet(t, 4)
			runner := newRunner(t, freshDB, freshDialect, set)
			applyVersions(t, runner, 4)

			longPlan := mustPlan(t, runner, migration.Down(2))
			other := mustPlan(t, runner, migration.Down(1))
			mustApply(t, runner, other, migration.AllowDestructive())

			report, err := runner.Apply(context.Background(), longPlan, migration.AllowDestructive())
			if !errors.Is(err, migration.ErrPlanStale) {
				t.Fatalf("stale long rollback after another rollback: %v, want ErrPlanStale", err)
			}
			if len(report.Steps) != 0 {
				t.Fatalf("stale report = %+v", report)
			}
			status, statusErr := runner.Status(context.Background())
			if statusErr != nil {
				t.Fatalf("Status: %v", statusErr)
			}
			if len(status.Entries) != 3 || status.Entries[2].Version != 3 {
				t.Fatalf("history = %+v", status.Entries)
			}
		})
		t.Run("other applied", func(t *testing.T) {
			freshDB, freshDialect := freshBackend(t, name)
			set := numberedSet(t, 5)
			runner := newRunner(t, freshDB, freshDialect, set)
			applyVersions(t, runner, 4)

			longPlan := mustPlan(t, runner, migration.Down(2))
			up := mustPlan(t, runner, migration.Up())
			if len(up.Steps) != 1 || up.Steps[0].Version != 5 {
				t.Fatalf("up plan = %+v", up.Steps)
			}
			mustApply(t, runner, up, migration.AllowDestructive())

			report, err := runner.Apply(context.Background(), longPlan, migration.AllowDestructive())
			if !errors.Is(err, migration.ErrPlanStale) {
				t.Fatalf("stale long rollback after another apply: %v, want ErrPlanStale", err)
			}
			if len(report.Steps) != 0 {
				t.Fatalf("stale report = %+v", report)
			}
			status, statusErr := runner.Status(context.Background())
			if statusErr != nil {
				t.Fatalf("Status: %v", statusErr)
			}
			if len(status.Entries) != 5 {
				t.Fatalf("history = %+v", status.Entries)
			}
		})
	})
}
