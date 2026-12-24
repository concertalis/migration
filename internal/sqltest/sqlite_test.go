package sqltest_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/concertalis/migration"
	checkdb "github.com/concertalis/migration/internal/sqltest"
	"github.com/concertalis/persistence/sqlite"
)

func TestSQLiteForeignKeysOffRebuildAndBrokenReference(t *testing.T) {
	db, err := sqlite.Open(checkdb.SQLitePath(t), sqlite.WithMaxOpenConns(1))
	if err != nil {
		t.Fatalf("open SQLite: %v", err)
	}
	checkdb.CloseAtEnd(t, db)
	set := makeSet(t, map[string]string{
		"0001_seed.up.sql": `CREATE TABLE parent (id INTEGER PRIMARY KEY);
CREATE TABLE child (id INTEGER PRIMARY KEY, parent_id INTEGER NOT NULL REFERENCES parent(id) ON DELETE CASCADE);
INSERT INTO parent (id) VALUES (1);
INSERT INTO child (id, parent_id) VALUES (10, 1);`,
		"0002_rebuild_parent.up.sql": `-- migration: foreign-keys-off
CREATE TABLE parent_new (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
INSERT INTO parent_new (id, name) SELECT id, '' FROM parent;
DROP TABLE parent;
ALTER TABLE parent_new RENAME TO parent;`,
		"0003_break_reference.up.sql": `-- migration: foreign-keys-off
INSERT INTO child (id, parent_id) VALUES (11, 999);`,
	})
	runner := newRunner(t, db, sqlite.Dialect(), set, migration.WithTable("concertalis_migrations"))
	mustApply(t, runner, mustPlan(t, runner, migration.UpTo(2)), migration.AllowDestructive())
	if got := scalarInt(t, db, "SELECT count(*) FROM child"); got != 1 {
		t.Fatalf("child rows after rebuild = %d, want 1", got)
	}
	if got := scalarInt(t, db, "SELECT count(*) FROM parent"); got != 1 {
		t.Fatalf("parent rows after rebuild = %d, want 1", got)
	}
	var fkOn int
	if err := db.QueryRowContext(context.Background(), "PRAGMA foreign_keys").Scan(&fkOn); err != nil {
		t.Fatalf("read foreign_keys: %v", err)
	}
	if fkOn != 1 {
		t.Fatalf("foreign_keys = %d after rebuild, want 1", fkOn)
	}

	plan := mustPlan(t, runner, migration.UpTo(3))
	report, applyErr := runner.Apply(context.Background(), plan)
	if applyErr == nil {
		t.Fatal("broken foreign key step succeeded")
	}
	if len(report.Steps) != 0 {
		t.Fatalf("broken step report = %+v", report)
	}
	if !strings.Contains(applyErr.Error(), "foreign-key") && !strings.Contains(applyErr.Error(), "foreign key") {
		t.Fatalf("broken reference error = %v", applyErr)
	}
	if got := scalarInt(t, db, "SELECT count(*) FROM child"); got != 1 {
		t.Fatalf("child rows after failed step = %d, want 1", got)
	}
	status, statusErr := runner.Status(context.Background())
	if statusErr != nil {
		t.Fatalf("Status: %v", statusErr)
	}
	if len(status.Entries) != 2 {
		t.Fatalf("history entries = %d, want 2: %+v", len(status.Entries), status.Entries)
	}
	if err := db.QueryRowContext(context.Background(), "PRAGMA foreign_keys").Scan(&fkOn); err != nil {
		t.Fatalf("read foreign_keys: %v", err)
	}
	if fkOn != 1 {
		t.Fatalf("foreign_keys = %d after failed step, want 1", fkOn)
	}
}

func TestSQLiteStartedAtIsTakenBeforeScript(t *testing.T) {
	db := checkdb.OpenSQLite(t, checkdb.SQLitePath(t))
	set := makeSet(t, map[string]string{
		"0001_work.up.sql": longStepSQL("sqlite", 1),
	})
	runner := newRunner(t, db, sqlite.Dialect(), set)
	mustApplyUp(t, runner)
	status, err := runner.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(status.Entries) != 1 {
		t.Fatalf("status entries = %+v", status.Entries)
	}
	entry := status.Entries[0]
	if entry.StartedAt.IsZero() || entry.FinishedAt.IsZero() {
		t.Fatalf("times are zero: %+v", entry)
	}
	if !entry.StartedAt.Before(entry.FinishedAt) {
		t.Fatalf("started_at %s is not before finished_at %s", entry.StartedAt, entry.FinishedAt)
	}
}

func TestSQLiteForeignKeyCheckWithoutRowID(t *testing.T) {
	db := checkdb.OpenSQLite(t, checkdb.SQLitePath(t), sqlite.WithMaxOpenConns(1))
	setup := []string{
		"PRAGMA foreign_keys = OFF",
		"CREATE TABLE parent (id TEXT PRIMARY KEY) WITHOUT ROWID",
		"CREATE TABLE child (id TEXT PRIMARY KEY, parent_id TEXT NOT NULL REFERENCES parent(id)) WITHOUT ROWID",
		"INSERT INTO child (id, parent_id) VALUES ('c1', 'missing')",
		"PRAGMA foreign_keys = ON",
	}
	for _, statement := range setup {
		if _, err := db.ExecContext(context.Background(), statement); err != nil {
			t.Fatalf("setup %q: %v", statement, err)
		}
	}
	set := makeSet(t, map[string]string{
		"0001_touch.up.sql": "-- migration: foreign-keys-off\nCREATE TABLE marker (id INTEGER PRIMARY KEY);",
		"0002_break.up.sql": "-- migration: foreign-keys-off\nINSERT INTO child (id, parent_id) VALUES ('c2', 'missing');",
	})
	runner := newRunner(t, db, sqlite.Dialect(), set)
	report := mustApply(t, runner, mustPlan(t, runner, migration.UpTo(1)))
	if len(report.Steps) != 1 {
		t.Fatalf("first step report = %+v", report.Steps)
	}
	if got := scalarInt(t, db, "SELECT count(*) FROM child"); got != 1 {
		t.Fatalf("child rows after first step = %d, want 1", got)
	}
	plan := mustPlan(t, runner, migration.UpTo(2))
	_, applyErr := runner.Apply(context.Background(), plan)
	if applyErr == nil {
		t.Fatal("new broken reference in WITHOUT ROWID table succeeded")
	}
	if !strings.Contains(applyErr.Error(), "foreign-key") && !strings.Contains(applyErr.Error(), "foreign key") {
		t.Fatalf("error = %v, want foreign-key violation", applyErr)
	}
	if got := scalarInt(t, db, "SELECT count(*) FROM child"); got != 1 {
		t.Fatalf("child rows after failed step = %d, want 1", got)
	}
}

func TestSQLiteOpenMemoryKeepsTablesAfterApply(t *testing.T) {
	db, err := sqlite.OpenMemory()
	if err != nil {
		t.Fatalf("OpenMemory: %v", err)
	}
	checkdb.CloseAtEnd(t, db)
	set := makeSet(t, map[string]string{
		"0001_create_items.up.sql": "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT);",
		"0002_insert_item.up.sql":  "INSERT INTO items (id, name) VALUES (1, 'kept');",
	})
	runner := newRunner(t, db, sqlite.Dialect(), set)
	report := mustApplyUp(t, runner)
	if len(report.Steps) != 2 {
		t.Fatalf("applied steps = %d, want 2", len(report.Steps))
	}
	if got := scalarInt(t, db, "SELECT count(*) FROM items"); got != 1 {
		t.Fatalf("items rows = %d, want 1", got)
	}
	status, statusErr := runner.Status(context.Background())
	if statusErr != nil {
		t.Fatalf("Status: %v", statusErr)
	}
	if len(status.Entries) != 2 {
		t.Fatalf("history entries = %d, want 2", len(status.Entries))
	}
}

func TestSQLiteDropTableWarningOnlyOnSQLite(t *testing.T) {
	db := checkdb.OpenSQLite(t, checkdb.SQLitePath(t))
	set := makeSet(t, map[string]string{
		"0001_drop_old.up.sql": "CREATE TABLE old (id INTEGER);\nDROP TABLE old;",
	})
	runner := newRunner(t, db, sqlite.Dialect(), set)
	plan := mustPlan(t, runner, migration.Up())
	if len(plan.Steps) != 1 || len(plan.Steps[0].Warnings) == 0 {
		t.Fatalf("SQLite plan warnings = %+v", plan.Steps)
	}
	if !containsString(plan.Steps[0].Warnings, "child rows") {
		t.Fatalf("warning does not explain child rows: %+v", plan.Steps[0].Warnings)
	}
}

func TestSQLiteCancelDuringStepKeepsPoolUsable(t *testing.T) {
	db := checkdb.OpenSQLite(t, checkdb.SQLitePath(t))
	set := makeSet(t, map[string]string{
		"0001_long.up.sql": longStepSQL("sqlite", 5),
	})
	runner := newRunner(t, db, sqlite.Dialect(), set)
	plan := mustPlan(t, runner, migration.Up())
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err := runner.Apply(ctx, plan)
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled step error = %v", err)
	}
	if err := checkdb.Pinger(context.Background(), db); err != nil {
		t.Fatalf("pool unusable after cancellation: %v", err)
	}
	status, statusErr := runner.Status(context.Background())
	if statusErr != nil {
		t.Fatalf("Status: %v", statusErr)
	}
	if len(status.Entries) != 0 {
		t.Fatalf("history after canceled step = %+v", status.Entries)
	}
}
