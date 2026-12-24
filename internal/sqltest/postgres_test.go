package sqltest_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/concertalis/migration"
	checkdb "github.com/concertalis/migration/internal/sqltest"
	"github.com/concertalis/persistence"
	"github.com/concertalis/persistence/postgres"
)

func TestPostgresConcurrentIndexWithoutDeadlock(t *testing.T) {
	dsn, _ := checkdb.PostgresSchemaDSN(t)
	db := checkdb.OpenPostgres(t, dsn)
	set := makeSet(t, map[string]string{
		"0001_create_items.up.sql": `CREATE TABLE items (id SERIAL PRIMARY KEY, name TEXT NOT NULL);
INSERT INTO items (name) SELECT md5(g::text) FROM generate_series(1, 200000) g;`,
		"0002_index.up.sql":   "-- migration: no-transaction\nCREATE INDEX CONCURRENTLY items_name_idx ON items (name);",
		"0002_index.down.sql": "-- migration: no-transaction\nDROP INDEX CONCURRENTLY items_name_idx;",
	})
	runner1 := newRunner(t, db, postgres.Dialect(), set)
	runner2 := newRunner(t, db, postgres.Dialect(), set)
	mustApply(t, runner1, mustPlan(t, runner1, migration.UpTo(1)))
	plan := mustPlan(t, runner1, migration.Up())
	if len(plan.Steps) != 1 || !plan.Steps[0].NoTransaction {
		t.Fatalf("plan = %+v", plan)
	}
	results := make(chan error, 2)
	go func() {
		_, err := runner1.Apply(context.Background(), plan)
		results <- err
	}()
	time.Sleep(15 * time.Millisecond)
	go func() {
		_, err := runner2.Apply(context.Background(), plan)
		results <- err
	}()
	for range 2 {
		select {
		case err := <-results:
			if err != nil && !errors.Is(err, migration.ErrPlanStale) {
				t.Fatalf("concurrent index apply: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent index apply did not finish")
		}
	}
	if got := scalarInt(t, db, "SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'items_name_idx'"); got != 1 {
		t.Fatalf("index count = %d, want 1", got)
	}
}

func TestPostgresNoTransactionFailureRunningAndResolve(t *testing.T) {
	db := checkdb.RequirePostgres(t)
	set := makeSet(t, map[string]string{
		"0001_fail.up.sql": "-- migration: no-transaction\nINSERT INTO missing_table (id) VALUES (1);",
		"0002_good.up.sql": "CREATE TABLE good (id INTEGER PRIMARY KEY);",
		"0003_fail.up.sql": "-- migration: no-transaction\nINSERT INTO missing_table_2 (id) VALUES (1);",
	})
	runner := newRunner(t, db, postgres.Dialect(), set)
	plan := mustPlan(t, runner, migration.Up())
	report, err := runner.Apply(context.Background(), plan)
	if err == nil {
		t.Fatal("failing no-transaction step succeeded")
	}
	if len(report.Steps) != 0 {
		t.Fatalf("report steps = %+v", report)
	}
	if !strings.Contains(err.Error(), "Resolve") {
		t.Fatalf("no-transaction error %q does not mention Resolve", err)
	}
	status, statusErr := runner.Status(context.Background())
	if statusErr != nil {
		t.Fatalf("Status: %v", statusErr)
	}
	if len(status.Entries) != 1 || status.Entries[0].State != migration.StateRunning || status.Entries[0].FinishedAt != (time.Time{}) {
		t.Fatalf("status after failed no-transaction step = %+v", status.Entries)
	}
	if _, planErr := runner.Plan(context.Background(), migration.Up()); !errors.Is(planErr, migration.ErrUnfinished) {
		t.Fatalf("Plan while running: %v, want ErrUnfinished", planErr)
	}
	if _, applyErr := runner.Apply(context.Background(), plan); !errors.Is(applyErr, migration.ErrUnfinished) {
		t.Fatalf("Apply while running: %v, want ErrUnfinished", applyErr)
	}
	if resolveErr := runner.Resolve(context.Background(), 1, migration.MarkApplied); resolveErr != nil {
		t.Fatalf("Resolve MarkApplied: %v", resolveErr)
	}
	status, err = runner.Status(context.Background())
	if err != nil {
		t.Fatalf("Status after MarkApplied: %v", err)
	}
	if len(status.Entries) != 1 || status.Entries[0].State != migration.StateApplied || status.Entries[0].FinishedAt.IsZero() {
		t.Fatalf("status after MarkApplied = %+v", status.Entries)
	}
	plan = mustPlan(t, runner, migration.Up())
	if len(plan.Steps) != 2 {
		t.Fatalf("plan after resolving version 1 = %+v", plan)
	}
	report, err = runner.Apply(context.Background(), plan)
	if err == nil {
		t.Fatal("second failing no-transaction step succeeded")
	}
	if len(report.Steps) != 1 || report.Steps[0].Version != 2 {
		t.Fatalf("report = %+v, want version 2 completed", report)
	}
	if got := scalarInt(t, db, "SELECT count(*) FROM good"); got != 0 {
		// The table exists and is empty; count(*) returns 0.
		t.Fatalf("good row count = %d", got)
	}
	status, err = runner.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(status.Entries) != 3 || status.Entries[2].State != migration.StateRunning {
		t.Fatalf("status after second failure = %+v", status.Entries)
	}
	if resolveErr := runner.Resolve(context.Background(), 3, migration.MarkNotApplied); resolveErr != nil {
		t.Fatalf("Resolve MarkNotApplied: %v", resolveErr)
	}
	status, err = runner.Status(context.Background())
	if err != nil {
		t.Fatalf("Status after MarkNotApplied: %v", err)
	}
	if len(status.Entries) != 2 {
		t.Fatalf("status after MarkNotApplied = %+v", status.Entries)
	}
	plan = mustPlan(t, runner, migration.Up())
	if len(plan.Steps) != 1 || plan.Steps[0].Version != 3 {
		t.Fatalf("plan after MarkNotApplied = %+v", plan)
	}
}

func TestPostgresPGDumpHeaderRestoresSearchPath(t *testing.T) {
	dsn, schema := checkdb.PostgresSchemaDSN(t)
	db := checkdb.OpenPostgres(t, dsn)
	script := fmt.Sprintf("SELECT pg_catalog.set_config('search_path', '', false);\nCREATE TABLE \"%s\".\"widgets\" (id INTEGER PRIMARY KEY);", schema)
	set := makeSet(t, map[string]string{
		"0001_pg_dump.up.sql": script,
	})
	runner := newRunner(t, db, postgres.Dialect(), set)
	mustApplyUp(t, runner)
	if !tableExists(t, db, "postgres", "widgets") {
		t.Fatal("widgets table missing after pg_dump-style script")
	}
	var searchPath string
	if err := db.QueryRowContext(context.Background(), "SELECT current_setting('search_path')").Scan(&searchPath); err != nil {
		t.Fatalf("read search_path: %v", err)
	}
	if strings.TrimSpace(searchPath) == "" {
		t.Fatal("search_path is empty after Apply")
	}
	if _, err := db.ExecContext(context.Background(), "CREATE TABLE next_user (id INTEGER)"); err != nil {
		t.Fatalf("next user of the pool failed: %v", err)
	}
	if !tableExists(t, db, "postgres", "next_user") {
		t.Fatal("next user table was not created in the schema")
	}
}

func TestPostgresCancelAndPanicReleaseLock(t *testing.T) {
	dsn, schema := checkdb.PostgresSchemaDSN(t)
	db1 := checkdb.OpenPostgres(t, dsn)
	db2 := checkdb.OpenPostgres(t, dsn)
	key := testLockKey(schema, "concertalis_migrations")

	set := makeSet(t, map[string]string{
		"0001_long.up.sql": "SELECT pg_sleep(10);",
	})
	runner := newRunner(t, db1, postgres.Dialect(), set)
	plan := mustPlan(t, runner, migration.Up())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := runner.Apply(ctx, plan)
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Apply error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled Apply did not return")
	}
	assertLockFree(t, db2, key)
	if pingErr := checkdb.Pinger(context.Background(), db1); pingErr != nil {
		t.Fatalf("db1 unusable after cancellation: %v", pingErr)
	}
	status, err := runner.Status(context.Background())
	if err != nil {
		t.Fatalf("Status after cancellation: %v", err)
	}
	if len(status.Entries) != 0 {
		t.Fatalf("history after cancellation = %+v", status.Entries)
	}

	panicDialect := &panickingDialect{Dialect: postgres.Dialect()}
	panicSet := makeSet(t, map[string]string{
		"0001_fail.up.sql": "INSERT INTO missing_table (id) VALUES (1);",
	})
	panicRunner := newRunner(t, db1, panicDialect, panicSet)
	panicPlan := mustPlan(t, panicRunner, migration.Up())
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = panicRunner.Apply(context.Background(), panicPlan)
	}()
	if recovered != "boom" {
		t.Fatalf("recovered = %v, want boom", recovered)
	}
	assertLockFree(t, db2, key)
	if pingErr := checkdb.Pinger(context.Background(), db1); pingErr != nil {
		t.Fatalf("db1 unusable after panic: %v", pingErr)
	}
	status, err = panicRunner.Status(context.Background())
	if err != nil {
		t.Fatalf("Status after panic: %v", err)
	}
	if len(status.Entries) != 0 {
		t.Fatalf("history after panic = %+v", status.Entries)
	}
}

func assertLockFree(t *testing.T, db *sql.DB, key int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var acquired bool
	for {
		if err := db.QueryRowContext(context.Background(), "SELECT pg_try_advisory_lock($1)", key).Scan(&acquired); err != nil {
			t.Fatalf("try advisory lock: %v", err)
		}
		if acquired || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !acquired {
		t.Fatal("advisory lock is still held after Apply returned")
	}
	var unlocked bool
	if err := db.QueryRowContext(context.Background(), "SELECT pg_advisory_unlock($1)", key).Scan(&unlocked); err != nil {
		t.Fatalf("unlock advisory lock: %v", err)
	}
	if !unlocked {
		t.Fatal("advisory lock was not released")
	}
}

func testLockKey(schema, table string) int64 {
	sum := sha256.Sum256([]byte(schema + "\x00" + table))
	// #nosec G115 -- the eight-byte conversion is intentional in the test too.
	return int64(binary.BigEndian.Uint64(sum[:8]))
}

type panickingDialect struct {
	persistence.Dialect
	once sync.Once
}

func (d *panickingDialect) CheckTransaction(ctx context.Context, tx persistence.Querier) error {
	d.once.Do(func() { panic("boom") })
	return d.Dialect.CheckTransaction(ctx, tx)
}
