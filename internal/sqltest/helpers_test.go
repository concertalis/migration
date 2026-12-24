package sqltest_test

import (
	"context"
	"database/sql"
	"testing"
	"testing/fstest"

	"github.com/concertalis/migration"
	checkdb "github.com/concertalis/migration/internal/sqltest"
	"github.com/concertalis/persistence"
	"github.com/concertalis/persistence/postgres"
	"github.com/concertalis/persistence/sqlite"
)

func eachBackend(t *testing.T, fn func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		db := checkdb.OpenSQLite(t, checkdb.SQLitePath(t))
		fn(t, "sqlite", db, sqlite.Dialect())
	})
	t.Run("postgres", func(t *testing.T) {
		db := checkdb.RequirePostgres(t)
		fn(t, "postgres", db, postgres.Dialect())
	})
}

func freshBackend(t *testing.T, name string) (*sql.DB, persistence.Dialect) {
	t.Helper()
	if name == "postgres" {
		return checkdb.RequirePostgres(t), postgres.Dialect()
	}
	return checkdb.OpenSQLite(t, checkdb.SQLitePath(t)), sqlite.Dialect()
}

func mapFSWith(name, content string) fstest.MapFS {
	return fstest.MapFS{name: &fstest.MapFile{Data: []byte(content)}}
}

func makeSet(t *testing.T, files map[string]string) *migration.Set {
	t.Helper()
	fsys := fstest.MapFS{}
	for name, content := range files {
		fsys["migrations/"+name] = &fstest.MapFile{Data: []byte(content)}
	}
	set, err := migration.Load(fsys, "migrations")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return set
}

func newRunner(t *testing.T, db *sql.DB, dialect persistence.Dialect, set *migration.Set, opts ...migration.Option) *migration.Runner {
	t.Helper()
	runner, err := migration.New(db, dialect, set, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return runner
}

func mustPlan(t *testing.T, runner *migration.Runner, target migration.Target, opts ...migration.Option) migration.Plan {
	t.Helper()
	plan, err := runner.Plan(context.Background(), target, opts...)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return plan
}

func mustApply(t *testing.T, runner *migration.Runner, plan migration.Plan, opts ...migration.Option) migration.Report {
	t.Helper()
	report, err := runner.Apply(context.Background(), plan, opts...)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	return report
}

func mustApplyUp(t *testing.T, runner *migration.Runner, opts ...migration.Option) migration.Report {
	t.Helper()
	plan := mustPlan(t, runner, migration.Up())
	return mustApply(t, runner, plan, opts...)
}

func tableExists(t *testing.T, db *sql.DB, dialectName, table string) bool {
	t.Helper()
	var count int
	var query string
	if dialectName == "postgres" {
		query = "SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = $1"
	} else {
		query = "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?"
	}
	if err := db.QueryRowContext(context.Background(), query, table).Scan(&count); err != nil {
		t.Fatalf("tableExists(%s): %v", table, err)
	}
	return count > 0
}

func scalarInt(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var value int
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return value
}

func catalogTableCount(t *testing.T, db *sql.DB, dialectName string) int {
	t.Helper()
	if dialectName == "postgres" {
		return scalarInt(t, db, "SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema()")
	}
	return scalarInt(t, db, "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'")
}
