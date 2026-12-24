package sqltest_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/concertalis/migration"
	checkdb "github.com/concertalis/migration/internal/sqltest"
	"github.com/concertalis/persistence"
	"github.com/concertalis/persistence/postgres"
	"github.com/concertalis/persistence/sqlite"
)

type execHook func(query string, result driver.Result, err error)

type hookedDriver struct {
	base            driver.Driver
	after           execHook
	afterQueryClose func(query string)
}

func (d *hookedDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &hookedConn{Conn: conn, after: d.after, afterQueryClose: d.afterQueryClose}, nil
}

type hookedConn struct {
	driver.Conn
	after           execHook
	afterQueryClose func(query string)
}

func (c *hookedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	execer, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	result, err := execer.ExecContext(ctx, query, args)
	if c.after != nil {
		c.after(query, result, err)
	}
	return result, err
}

func (c *hookedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	queryer, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := queryer.QueryContext(ctx, query, args)
	if err != nil || c.afterQueryClose == nil {
		return rows, err
	}
	return &hookedRows{Rows: rows, query: query, after: c.afterQueryClose}, nil
}

//nolint:govet // fieldalignment: small test rows wrapper.
type hookedRows struct {
	driver.Rows
	query  string
	after  func(string)
	closed bool
}

func (r *hookedRows) Close() error {
	err := r.Rows.Close()
	if !r.closed {
		r.closed = true
		r.after(r.query)
	}
	return err
}

func (c *hookedConn) begin(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("wrapped driver does not support BeginTx")
	}
	return beginner.BeginTx(ctx, opts)
}

func (c *hookedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.begin(ctx, opts)
}

func (c *hookedConn) Prepare(query string) (driver.Stmt, error) {
	return c.Conn.Prepare(query)
}

func (c *hookedConn) Close() error { return c.Conn.Close() }

func (c *hookedConn) Begin() (driver.Tx, error) {
	return c.begin(context.Background(), driver.TxOptions{})
}

func (c *hookedConn) Ping(ctx context.Context) error {
	if pinger, ok := c.Conn.(driver.Pinger); ok {
		return pinger.Ping(ctx)
	}
	return nil
}

var hookedDriverSeq atomic.Uint64

func openHookedSQLite(t *testing.T, after execHook) (*sql.DB, persistence.Dialect) {
	t.Helper()
	db, _, dialect := openHookedSQLiteWith(t, after, nil)
	return db, dialect
}

func openHookedSQLiteWith(t *testing.T, after execHook, afterQueryClose func(string)) (*sql.DB, *sql.DB, persistence.Dialect) {
	t.Helper()
	path := checkdb.SQLitePath(t)
	base, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("open base SQLite: %v", err)
	}
	checkdb.CloseAtEnd(t, base)
	baseDriver := base.Driver()
	name := fmt.Sprintf("sqlite-hooked-%d", hookedDriverSeq.Add(1))
	sql.Register(name, &hookedDriver{base: baseDriver, after: after, afterQueryClose: afterQueryClose})
	db, err := sql.Open(name, sqliteDSN(path))
	if err != nil {
		t.Fatalf("open hooked SQLite: %v", err)
	}
	checkdb.CloseAtEnd(t, db)
	return db, base, sqlite.Dialect()
}

func openHookedPostgres(t *testing.T, after execHook) (*sql.DB, persistence.Dialect) {
	t.Helper()
	db, _, dialect := openHookedPostgresWith(t, after, nil)
	return db, dialect
}

func openHookedPostgresWith(t *testing.T, after execHook, afterQueryClose func(string)) (*sql.DB, *sql.DB, persistence.Dialect) {
	t.Helper()
	dsn, _ := checkdb.PostgresSchemaDSN(t)
	base, err := postgres.Open(dsn)
	if err != nil {
		t.Fatalf("open base PostgreSQL: %v", err)
	}
	checkdb.CloseAtEnd(t, base)
	baseDriver := base.Driver()
	name := fmt.Sprintf("postgres-hooked-%d", hookedDriverSeq.Add(1))
	sql.Register(name, &hookedDriver{base: baseDriver, after: after, afterQueryClose: afterQueryClose})
	db, err := sql.Open(name, dsn)
	if err != nil {
		t.Fatalf("open hooked PostgreSQL: %v", err)
	}
	checkdb.CloseAtEnd(t, db)
	return db, base, postgres.Dialect()
}

func TestSQLiteNoTransactionFinalStateChecksRowsAffected(t *testing.T) {
	t.Run("up", func(t *testing.T) {
		var baseRunner *migration.Runner
		var resolveErr error
		fired := false
		after := func(query string, result driver.Result, err error) {
			if err == nil && !fired && strings.Contains(query, "CREATE TABLE nt_resolve_up") {
				fired = true
				resolveErr = baseRunner.Resolve(context.Background(), 1, migration.MarkApplied)
			}
		}
		db, base, dialect := openHookedSQLiteWith(t, after, nil)
		if err := checkdb.Pinger(context.Background(), db); err != nil {
			t.Fatalf("Pinger: %v", err)
		}
		set := makeSet(t, map[string]string{
			"0001_nt.up.sql": "-- migration: no-transaction\nCREATE TABLE nt_resolve_up (id INTEGER PRIMARY KEY);",
		})
		baseRunner = newRunner(t, base, dialect, set)
		runner := newRunner(t, db, dialect, set)
		plan := mustPlan(t, runner, migration.Up())
		_, applyErr := runner.Apply(context.Background(), plan)
		if applyErr == nil {
			t.Fatal("Apply reported success after the running row was resolved by another process")
		}
		if !strings.Contains(applyErr.Error(), "history row") && !strings.Contains(applyErr.Error(), "no longer running") {
			t.Fatalf("error = %v, want a message that the history row is no longer running", applyErr)
		}
		if resolveErr != nil {
			t.Fatalf("Resolve: %v", resolveErr)
		}
		if !tableExists(t, db, "sqlite", "nt_resolve_up") {
			t.Fatal("nt_resolve_up table missing after the script")
		}
		status, err := baseRunner.Status(context.Background())
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if len(status.Entries) != 1 || status.Entries[0].State != migration.StateApplied {
			t.Fatalf("history = %+v, want the Resolve result applied", status.Entries)
		}
	})
	t.Run("down", func(t *testing.T) {
		var baseRunner *migration.Runner
		var resolveErr error
		fired := false
		after := func(query string, result driver.Result, err error) {
			if err == nil && !fired && strings.Contains(query, "DROP TABLE nt_resolve_down") {
				fired = true
				resolveErr = baseRunner.Resolve(context.Background(), 1, migration.MarkApplied)
			}
		}
		db, base, dialect := openHookedSQLiteWith(t, after, nil)
		if err := checkdb.Pinger(context.Background(), db); err != nil {
			t.Fatalf("Pinger: %v", err)
		}
		set := makeSet(t, map[string]string{
			"0001_nt.up.sql":   "CREATE TABLE nt_resolve_down (id INTEGER PRIMARY KEY);",
			"0001_nt.down.sql": "-- migration: no-transaction\nDROP TABLE nt_resolve_down;",
		})
		baseRunner = newRunner(t, base, dialect, set)
		runner := newRunner(t, db, dialect, set)
		mustApplyUp(t, runner)
		downPlan := mustPlan(t, runner, migration.Down(1))
		_, applyErr := runner.Apply(context.Background(), downPlan, migration.AllowDestructive())
		if applyErr == nil {
			t.Fatal("rollback reported success after the running row was resolved by another process")
		}
		if !strings.Contains(applyErr.Error(), "history row") && !strings.Contains(applyErr.Error(), "no longer running") {
			t.Fatalf("error = %v, want a message that the history row is no longer running", applyErr)
		}
		if resolveErr != nil {
			t.Fatalf("Resolve: %v", resolveErr)
		}
		if tableExists(t, db, "sqlite", "nt_resolve_down") {
			t.Fatal("nt_resolve_down table still exists after the down script")
		}
		status, err := baseRunner.Status(context.Background())
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if len(status.Entries) != 1 || status.Entries[0].State != migration.StateApplied {
			t.Fatalf("history = %+v, want the Resolve result applied", status.Entries)
		}
	})
}

func TestNoTransactionStepSavesAppliedWhenContextEndsAfterScript(t *testing.T) {
	const script = "CREATE TABLE nontx_after_cancel (id INTEGER PRIMARY KEY);"
	//nolint:govet // fieldalignment: small test table.
	scenarios := []struct {
		name string
		open func(*testing.T, execHook) (*sql.DB, persistence.Dialect)
	}{
		{name: "sqlite", open: openHookedSQLite},
		{name: "postgres", open: openHookedPostgres},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			var mu sync.Mutex
			var cancel context.CancelFunc
			after := func(query string, result driver.Result, err error) {
				if err == nil && strings.Contains(query, "nontx_after_cancel") {
					mu.Lock()
					c := cancel
					mu.Unlock()
					if c != nil {
						c()
					}
				}
			}
			db, dialect := scenario.open(t, after)
			if err := checkdb.Pinger(context.Background(), db); err != nil {
				t.Fatalf("Pinger: %v", err)
			}
			set := makeSet(t, map[string]string{
				"0001_nontx.up.sql": "-- migration: no-transaction\n" + script,
			})
			runner := newRunner(t, db, dialect, set)
			plan := mustPlan(t, runner, migration.Up())
			ctx, cancelFn := context.WithCancel(context.Background())
			mu.Lock()
			cancel = cancelFn
			mu.Unlock()
			report, err := runner.Apply(ctx, plan)
			if err != nil {
				t.Fatalf("Apply: %v", err)
			}
			if len(report.Steps) != 1 || report.Steps[0].Version != 1 {
				t.Fatalf("report = %+v", report.Steps)
			}
			status, err := runner.Status(context.Background())
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if len(status.Entries) != 1 || status.Entries[0].State != migration.StateApplied || status.Entries[0].FinishedAt.IsZero() {
				t.Fatalf("status after canceled context = %+v", status.Entries)
			}
		})
	}
}
