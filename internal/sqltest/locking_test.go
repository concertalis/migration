package sqltest_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/concertalis/migration"
	checkdb "github.com/concertalis/migration/internal/sqltest"
	"github.com/concertalis/persistence"
	"github.com/concertalis/persistence/postgres"
	"github.com/concertalis/persistence/sqlite"
)

func longStepSQL(name string, seconds int) string {
	if name == "postgres" {
		return fmt.Sprintf("SELECT pg_sleep(%d);", seconds)
	}
	n := seconds * cteRowsPerSecond
	return fmt.Sprintf("WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < %d) SELECT count(*) FROM c;", n)
}

func TestConcurrentRunnersApplyEachStepOnce(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_log.up.sql": "CREATE TABLE applied_log (name TEXT NOT NULL);\nINSERT INTO applied_log (name) VALUES ('0001');",
			"0002_log.up.sql": "INSERT INTO applied_log (name) VALUES ('0002');",
			"0003_log.up.sql": "INSERT INTO applied_log (name) VALUES ('0003');",
		})
		runner := newRunner(t, db, dialect, set)
		plan := mustPlan(t, runner, migration.Up())
		const runners = 8
		start := make(chan struct{})
		errs := make(chan error, runners)
		var wg sync.WaitGroup
		for range runners {
			wg.Go(func() {
				<-start
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				_, err := runner.Apply(ctx, plan)
				errs <- err
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		successes := 0
		for err := range errs {
			switch {
			case err == nil:
				successes++
			case errors.Is(err, migration.ErrPlanStale):
			default:
				t.Fatalf("unexpected concurrent error: %v", err)
			}
		}
		if successes == 0 {
			t.Fatal("no runner succeeded")
		}
		if got := scalarInt(t, db, "SELECT count(*) FROM applied_log"); got != 3 {
			t.Fatalf("applied_log rows = %d, want 3", got)
		}
		if got := scalarInt(t, db, "SELECT count(DISTINCT name) FROM applied_log"); got != 3 {
			t.Fatalf("applied_log distinct names = %d, want 3", got)
		}
		status, err := runner.Status(context.Background())
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if len(status.Entries) != 3 {
			t.Fatalf("history entries = %d, want 3", len(status.Entries))
		}
		_ = name
	})
}

func TestLongStepSecondRunnerSucceeds(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_long.up.sql": longStepSQL(name, 6),
		})
		runner1 := newRunner(t, db, dialect, set)
		runner2 := newRunner(t, db, dialect, set)
		plan := mustPlan(t, runner1, migration.Up())
		first := make(chan error, 1)
		go func() {
			_, err := runner1.Apply(context.Background(), plan)
			first <- err
		}()
		time.Sleep(250 * time.Millisecond)
		start := time.Now()
		report, err := runner2.Apply(context.Background(), plan)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("waiting runner: %v", err)
		}
		if len(report.Steps) != 0 {
			t.Fatalf("waiting runner applied %+v", report.Steps)
		}
		if elapsed < 3*time.Second {
			t.Fatalf("waiting runner returned after %s, did not wait for the long step", elapsed)
		}
		select {
		case err := <-first:
			if err != nil {
				t.Fatalf("first runner: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("long step did not finish")
		}
		status, statusErr := runner1.Status(context.Background())
		if statusErr != nil {
			t.Fatalf("Status: %v", statusErr)
		}
		if len(status.Entries) != 1 || status.Entries[0].Version != 1 {
			t.Fatalf("history = %+v", status.Entries)
		}
	})
}

func TestLockTimeoutAndCancelWhileWaiting(t *testing.T) {
	eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
		set := makeSet(t, map[string]string{
			"0001_long.up.sql": longStepSQL(name, 2),
		})
		runner1 := newRunner(t, db, dialect, set)
		slowTimeout := newRunner(t, db, dialect, set, migration.WithLockTimeout(120*time.Millisecond))
		plan := mustPlan(t, runner1, migration.Up())

		first := make(chan error, 1)
		go func() {
			_, err := runner1.Apply(context.Background(), plan)
			first <- err
		}()
		time.Sleep(200 * time.Millisecond)
		start := time.Now()
		_, timeoutErr := slowTimeout.Apply(context.Background(), plan)
		if !errors.Is(timeoutErr, migration.ErrLockTimeout) {
			t.Fatalf("lock timeout error = %v, want ErrLockTimeout", timeoutErr)
		}
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("lock timeout took %s", elapsed)
		}

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(80 * time.Millisecond)
			cancel()
		}()
		start = time.Now()
		_, cancelErr := runner1.Apply(ctx, plan)
		if cancelErr == nil || (!errors.Is(cancelErr, context.Canceled) && !errors.Is(cancelErr, context.DeadlineExceeded)) {
			t.Fatalf("canceled wait error = %v", cancelErr)
		}
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("cancel while waiting took %s", elapsed)
		}
		select {
		case err := <-first:
			if err != nil {
				t.Fatalf("first runner: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("slow step did not finish")
		}
	})
}

func TestOneConnectionPoolDoesNotHang(t *testing.T) {
	setFiles := map[string]string{
		"0001_create_a.up.sql": "CREATE TABLE a (id INTEGER PRIMARY KEY);",
		"0002_create_b.up.sql": "CREATE TABLE b (id INTEGER PRIMARY KEY);",
	}
	scenario := func(t *testing.T, db *sql.DB, dialect persistence.Dialect) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		set := makeSet(t, setFiles)
		runner := newRunner(t, db, dialect, set)
		plan, err := runner.Plan(ctx, migration.Up())
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if _, applyErr := runner.Apply(ctx, plan); applyErr != nil {
			t.Fatalf("Apply: %v", applyErr)
		}
		status, err := runner.Status(ctx)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if len(status.Entries) != 2 {
			t.Fatalf("history entries = %d, want 2", len(status.Entries))
		}
		plan, err = runner.Plan(ctx, migration.Up())
		if err != nil {
			t.Fatalf("Plan again: %v", err)
		}
		if len(plan.Steps) != 0 {
			t.Fatalf("pending plan = %+v", plan)
		}
	}
	t.Run("sqlite", func(t *testing.T) {
		db, err := sqlite.Open(checkdb.SQLitePath(t), sqlite.WithMaxOpenConns(1))
		if err != nil {
			t.Fatalf("open SQLite: %v", err)
		}
		checkdb.CloseAtEnd(t, db)
		scenario(t, db, sqlite.Dialect())
	})
	t.Run("postgres", func(t *testing.T) {
		dsn, _ := checkdb.PostgresSchemaDSN(t)
		db := checkdb.OpenPostgres(t, dsn, postgres.WithMaxOpenConns(1))
		scenario(t, db, postgres.Dialect())
	})
}

func TestSQLitePanicDuringStepRestoresConnection(t *testing.T) {
	db, err := sqlite.Open(checkdb.SQLitePath(t), sqlite.WithMaxOpenConns(1))
	if err != nil {
		t.Fatalf("open SQLite: %v", err)
	}
	checkdb.CloseAtEnd(t, db)
	set := makeSet(t, map[string]string{
		"0001_fail.up.sql": "-- migration: foreign-keys-off\nINSERT INTO missing_table (id) VALUES (1);",
	})
	dialect := &panickingDialect{Dialect: sqlite.Dialect()}
	runner := newRunner(t, db, dialect, set)
	plan := mustPlan(t, runner, migration.Up())
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = runner.Apply(context.Background(), plan)
	}()
	if recovered != "boom" {
		t.Fatalf("recovered = %v, want boom", recovered)
	}
	if err := checkdb.Pinger(context.Background(), db); err != nil {
		t.Fatalf("pool unusable after panic: %v", err)
	}
	var fkOn int
	if err := db.QueryRowContext(context.Background(), "PRAGMA foreign_keys").Scan(&fkOn); err != nil {
		t.Fatalf("read foreign_keys: %v", err)
	}
	if fkOn != 1 {
		t.Fatalf("foreign_keys = %d after panic, want 1", fkOn)
	}
	status, statusErr := runner.Status(context.Background())
	if statusErr != nil {
		t.Fatalf("Status: %v", statusErr)
	}
	if len(status.Entries) != 0 {
		t.Fatalf("history after panic = %+v", status.Entries)
	}
}
