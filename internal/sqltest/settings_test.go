package sqltest_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/concertalis/migration"
	checkdb "github.com/concertalis/migration/internal/sqltest"
	"github.com/concertalis/persistence/postgres"
	"github.com/concertalis/persistence/sqlite"
)

func postgresWithRestrictedRole(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dsn, schema := checkdb.PostgresSchemaDSN(t)
	db := checkdb.OpenPostgres(t, dsn)
	role := "role_" + strings.TrimPrefix(schema, "mig_")
	if _, err := db.Exec(`CREATE ROLE "` + role + `" NOLOGIN`); err != nil {
		t.Fatalf("create role %s: %v", role, err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP ROLE IF EXISTS "` + role + `"`)
	})
	return db, role
}

func TestPostgresRoleAndSessionAuthorizationResetBetweenSteps(t *testing.T) {
	t.Run("normal step set role", func(t *testing.T) {
		db, role := postgresWithRestrictedRole(t)
		set := makeSet(t, map[string]string{
			"0001_set_role.up.sql":   fmt.Sprintf("SET ROLE \"%s\";", role),
			"0002_after_role.up.sql": "CREATE TABLE after_role (id INTEGER PRIMARY KEY);",
		})
		runner := newRunner(t, db, postgres.Dialect(), set)
		report := mustApplyUp(t, runner)
		if len(report.Steps) != 2 {
			t.Fatalf("applied steps = %+v, want 2", report.Steps)
		}
		if !tableExists(t, db, "postgres", "after_role") {
			t.Fatal("step after SET ROLE did not run as the original role")
		}
	})
	t.Run("normal step set session authorization", func(t *testing.T) {
		db, role := postgresWithRestrictedRole(t)
		set := makeSet(t, map[string]string{
			"0001_set_session.up.sql":   fmt.Sprintf("SET SESSION AUTHORIZATION \"%s\";", role),
			"0002_after_session.up.sql": "CREATE TABLE after_session (id INTEGER PRIMARY KEY);",
		})
		runner := newRunner(t, db, postgres.Dialect(), set)
		report := mustApplyUp(t, runner)
		if len(report.Steps) != 2 {
			t.Fatalf("applied steps = %+v, want 2", report.Steps)
		}
		if !tableExists(t, db, "postgres", "after_session") {
			t.Fatal("step after SET SESSION AUTHORIZATION did not run as the original session user")
		}
	})
	t.Run("no-transaction step set role", func(t *testing.T) {
		db, role := postgresWithRestrictedRole(t)
		set := makeSet(t, map[string]string{
			"0001_set_role.up.sql":   fmt.Sprintf("-- migration: no-transaction\nSET ROLE \"%s\";", role),
			"0002_after_role.up.sql": "CREATE TABLE after_nontx_role (id INTEGER PRIMARY KEY);",
		})
		runner := newRunner(t, db, postgres.Dialect(), set)
		report := mustApplyUp(t, runner)
		if len(report.Steps) != 2 {
			t.Fatalf("applied steps = %+v, want 2", report.Steps)
		}
		if !tableExists(t, db, "postgres", "after_nontx_role") {
			t.Fatal("step after no-transaction SET ROLE did not run as the original role")
		}
	})
}

type failingRestoreDriver struct {
	base     driver.Driver
	failNext *atomic.Bool
}

func (d *failingRestoreDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &failingRestoreConn{Conn: conn, failNext: d.failNext}, nil
}

type failingRestoreConn struct {
	driver.Conn
	failNext *atomic.Bool
}

func (c *failingRestoreConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if strings.EqualFold(strings.TrimSpace(query), "PRAGMA foreign_keys = 1") && c.failNext.CompareAndSwap(true, false) {
		return nil, errors.New("injected foreign_keys restore failure")
	}
	execer, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return execer.ExecContext(ctx, query, args)
}

func (c *failingRestoreConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	queryer, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return queryer.QueryContext(ctx, query, args)
}

func (c *failingRestoreConn) begin(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("wrapped driver does not support BeginTx")
	}
	return beginner.BeginTx(ctx, opts)
}

func (c *failingRestoreConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.begin(ctx, opts)
}

func (c *failingRestoreConn) Prepare(query string) (driver.Stmt, error) {
	return c.Conn.Prepare(query)
}

func (c *failingRestoreConn) Close() error { return c.Conn.Close() }

func (c *failingRestoreConn) Begin() (driver.Tx, error) {
	return c.begin(context.Background(), driver.TxOptions{})
}

func sqliteDSN(path string) string {
	escaped := (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath()
	if strings.HasPrefix(escaped, "/") {
		escaped = "//" + escaped
	}
	query := url.Values{}
	query.Set("_busy_timeout", "5000")
	query.Set("_foreign_keys", "1")
	query.Set("_journal_mode", "WAL")
	query.Set("_txlock", "immediate")
	return "file:" + escaped + "?" + query.Encode()
}

func TestSQLiteForeignKeysRestoreFailureReturnsErrorAndDropsConnection(t *testing.T) {
	path := checkdb.SQLitePath(t)
	base, err := sqlite.Open(path)
	if err != nil {
		t.Fatalf("open base SQLite: %v", err)
	}
	baseDriver := base.Driver()
	_ = base.Close()

	var failNext atomic.Bool
	failNext.Store(true)
	driverName := fmt.Sprintf("sqlite-restore-fail-%d", failCounter.Add(1))
	sql.Register(driverName, &failingRestoreDriver{base: baseDriver, failNext: &failNext})
	db, err := sql.Open(driverName, sqliteDSN(path))
	if err != nil {
		t.Fatalf("open wrapped SQLite: %v", err)
	}
	db.SetMaxOpenConns(1)
	checkdb.CloseAtEnd(t, db)
	if err := checkdb.Pinger(context.Background(), db); err != nil {
		t.Fatalf("Pinger: %v", err)
	}

	set := makeSet(t, map[string]string{
		"0001_off.up.sql": "-- migration: foreign-keys-off\nCREATE TABLE parent (id INTEGER PRIMARY KEY);",
	})
	runner := newRunner(t, db, sqlite.Dialect(), set)
	plan := mustPlan(t, runner, migration.Up())
	report, applyErr := runner.Apply(context.Background(), plan)
	if applyErr == nil {
		t.Fatal("Apply succeeded despite failing foreign_keys restore")
	}
	if !strings.Contains(applyErr.Error(), "foreign_keys") {
		t.Fatalf("error = %v, want foreign_keys restore error", applyErr)
	}
	if len(report.Steps) != 1 || report.Steps[0].Version != 1 || report.Steps[0].Direction != migration.DirectionUp {
		t.Fatalf("report = %+v, want version 1 listed as finished", report.Steps)
	}
	status, statusErr := runner.Status(context.Background())
	if statusErr != nil {
		t.Fatalf("Status: %v", statusErr)
	}
	if len(status.Entries) != 1 || status.Entries[0].Version != 1 || status.Entries[0].State != migration.StateApplied {
		t.Fatalf("history = %+v, want version 1 applied", status.Entries)
	}
	var fkOn int
	if err := db.QueryRowContext(context.Background(), "PRAGMA foreign_keys").Scan(&fkOn); err != nil {
		t.Fatalf("read foreign_keys: %v", err)
	}
	if fkOn != 1 {
		t.Fatalf("connection returned to the pool with foreign_keys = %d, want 1", fkOn)
	}
	if err := checkdb.Pinger(context.Background(), db); err != nil {
		t.Fatalf("pool unusable after restore failure: %v", err)
	}
}

var failCounter atomic.Uint64
