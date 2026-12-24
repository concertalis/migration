// Package sqltest holds helpers for tests that need a real SQL driver.
//
// It lives in internal/ so nothing outside the repository can import it. The
// tests use the local Migration module through a replace directive and
// Persistence's SQLite and PostgreSQL adapters at v0.1.0.
package sqltest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/concertalis/persistence/postgres"
	"github.com/concertalis/persistence/sqlite"
)

// PostgresDSNEnv holds the connection string for tests that need PostgreSQL.
const PostgresDSNEnv = "MIGRATION_POSTGRES_DSN"

// RequirePostgresEnv makes a missing PostgreSQL server a test failure.
const RequirePostgresEnv = "MIGRATION_REQUIRE_POSTGRES"

// SQLitePath returns a fresh database file path inside the test's temporary
// directory.
func SQLitePath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "migration.db")
}

// OpenSQLite opens a SQLite database file for a test. The database is closed
// when the test ends, after checking that no connection is still in use.
func OpenSQLite(t *testing.T, path string, opts ...sqlite.Option) *sql.DB {
	t.Helper()
	db, err := sqlite.Open(path, opts...)
	if err != nil {
		t.Fatalf("open SQLite database: %v", err)
	}
	CloseAtEnd(t, db)
	return db
}

// RequirePostgresDSN returns the PostgreSQL DSN or stops the test. Without
// MIGRATION_POSTGRES_DSN the test is skipped with a clear message. When
// MIGRATION_REQUIRE_POSTGRES is set, a missing DSN is a failure instead.
func RequirePostgresDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv(PostgresDSNEnv)
	if strings.TrimSpace(dsn) != "" {
		return dsn
	}
	if strings.TrimSpace(os.Getenv(RequirePostgresEnv)) != "" {
		t.Fatalf("%s is set but %s is empty; start PostgreSQL or unset %s", RequirePostgresEnv, PostgresDSNEnv, RequirePostgresEnv)
	}
	t.Skipf("PostgreSQL tests skipped: set %s or run xdrun test:postgres", PostgresDSNEnv)
	return ""
}

// PostgresSchemaDSN creates a fresh schema, registers its removal when the
// test ends and returns a DSN whose connections use that schema as
// search_path. It gives each PostgreSQL test an empty catalog.
func PostgresSchemaDSN(t *testing.T) (string, string) {
	t.Helper()
	base := RequirePostgresDSN(t)
	schema := "mig_" + randomSuffix(t)
	admin, err := postgres.Open(base)
	if err != nil {
		t.Fatalf("open PostgreSQL admin pool: %v", err)
	}
	if _, err := admin.Exec("CREATE SCHEMA " + quoteIdent(schema)); err != nil {
		_ = admin.Close()
		t.Fatalf("create PostgreSQL schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP SCHEMA IF EXISTS " + quoteIdent(schema) + " CASCADE")
		_ = admin.Close()
	})
	return withSearchPath(base, schema), schema
}

// OpenPostgres opens a connection pool to the PostgreSQL server at dsn. The
// pool is closed when the test ends, after checking no connection is in use.
func OpenPostgres(t *testing.T, dsn string, opts ...postgres.Option) *sql.DB {
	t.Helper()
	db, err := postgres.Open(dsn, opts...)
	if err != nil {
		t.Fatalf("open PostgreSQL database: %v", err)
	}
	CloseAtEnd(t, db)
	return db
}

// RequirePostgres opens a PostgreSQL pool for a test in its own schema, or
// skips it when no server is configured.
func RequirePostgres(t *testing.T, opts ...postgres.Option) *sql.DB {
	t.Helper()
	dsn, _ := PostgresSchemaDSN(t)
	return OpenPostgres(t, dsn, opts...)
}

// CloseAtEnd closes db when the test ends. It reports a failure when a
// connection is still in use before the close.
func CloseAtEnd(t *testing.T, db *sql.DB) {
	t.Helper()
	t.Cleanup(func() {
		if inUse := db.Stats().InUse; inUse != 0 {
			t.Errorf("database has %d connection(s) in use at the end of the test", inUse)
		}
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
}

// Pinger checks that db answers a simple query.
func Pinger(ctx context.Context, db *sql.DB) error {
	var one int
	if err := db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("ping query: %w", err)
	}
	if one != 1 {
		return fmt.Errorf("ping query returned %d, want 1", one)
	}
	return nil
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	var data [8]byte
	if _, err := rand.Read(data[:]); err != nil {
		t.Fatalf("random suffix: %v", err)
	}
	return hex.EncodeToString(data[:])
}

func withSearchPath(dsn, schema string) string {
	escaped := url.QueryEscape(schema)
	if strings.Contains(dsn, "?") {
		return dsn + "&search_path=" + escaped
	}
	return dsn + "?search_path=" + escaped
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
