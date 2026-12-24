package migration_test

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/concertalis/migration"
)

func TestLoadReadsUpAndDownAndNormalizesChecksum(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		"migrations/0002_add_email.up.sql":   &fstest.MapFile{Data: []byte("ALTER TABLE users ADD COLUMN email TEXT;\r\n")},
		"migrations/0002_add_email.down.sql": &fstest.MapFile{Data: []byte("ALTER TABLE users DROP COLUMN email;\n")},
		"migrations/README.md":               &fstest.MapFile{Data: []byte("ignored")},
	}
	set, err := migration.Load(files, "migrations")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	migrations := set.Migrations()
	if len(migrations) != 1 {
		t.Fatalf("migrations = %d, want 1", len(migrations))
	}
	m := migrations[0]
	if m.Version != 2 || m.Name != "add_email" {
		t.Fatalf("migration = %+v", m)
	}
	if m.Down == nil || !m.Down.Destructive {
		t.Fatalf("down script = %+v", m.Down)
	}
	if m.Up.File != "migrations/0002_add_email.up.sql" {
		t.Fatalf("up file = %q", m.Up.File)
	}
	lfFiles := fstest.MapFS{
		"m/0002_add_email.up.sql": &fstest.MapFile{Data: []byte("ALTER TABLE users ADD COLUMN email TEXT;\n")},
	}
	lfSet, err := migration.Load(lfFiles, "m")
	if err != nil {
		t.Fatalf("Load LF: %v", err)
	}
	if lfSet.Migrations()[0].Checksum != m.Checksum {
		t.Fatalf("CRLF and LF checksums differ: %s vs %s", m.Checksum, lfSet.Migrations()[0].Checksum)
	}
}

func TestLoadAllowsBlockCommentsBeforeDirectives(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		"m/0001_rebuild.up.sql": &fstest.MapFile{Data: []byte("/* licence */\n-- migration: foreign-keys-off\nSELECT 1;")},
		"m/0002_danger.up.sql":  &fstest.MapFile{Data: []byte("/* licence */\n-- migration: destructive\nSELECT 1;")},
	}
	set, err := migration.Load(files, "m")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	migrations := set.Migrations()
	if len(migrations) != 2 {
		t.Fatalf("migrations = %d, want 2", len(migrations))
	}
	if !migrations[0].Up.ForeignKeysOff {
		t.Fatal("foreign-keys-off directive after a block comment was ignored")
	}
	if !migrations[1].Up.Destructive {
		t.Fatal("destructive directive after a block comment was ignored")
	}
}

func TestLoadRefusesDirectiveBelowFirstStatement(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		"m/0001_late.up.sql": &fstest.MapFile{Data: []byte("CREATE TABLE a (id INT);\n-- migration: foreign-keys-off\nSELECT 1;")},
	}
	_, err := migration.Load(files, "m")
	loadErr, ok := errors.AsType[*migration.LoadError](err)
	if !ok {
		t.Fatalf("error = %v, want *LoadError", err)
	}
	if len(loadErr.Problems) != 1 {
		t.Fatalf("problems = %+v, want 1", loadErr.Problems)
	}
	problem := loadErr.Problems[0]
	if problem.Line != 2 {
		t.Fatalf("problem line = %d, want 2: %+v", problem.Line, problem)
	}
	if !strings.Contains(problem.Message, "below the first") {
		t.Fatalf("problem message = %q, want below the first statement", problem.Message)
	}
	if !strings.Contains(err.Error(), ":2:") {
		t.Fatalf("error %q does not name line 2", err)
	}
}

func TestLoadRefusesDirectiveWithWrongCapitalsOrSpacing(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"capitals": "-- Migration: destructive\nSELECT 1;",
		"spacing":  "-- migration : destructive\nSELECT 1;",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			files := fstest.MapFS{
				"m/0001_bad.up.sql": &fstest.MapFile{Data: []byte(content)},
			}
			_, err := migration.Load(files, "m")
			loadErr, ok := errors.AsType[*migration.LoadError](err)
			if !ok {
				t.Fatalf("error = %v, want *LoadError", err)
			}
			if len(loadErr.Problems) != 1 || loadErr.Problems[0].Line != 1 {
				t.Fatalf("problems = %+v, want one at line 1", loadErr.Problems)
			}
			if !strings.Contains(loadErr.Problems[0].Message, "directive") {
				t.Fatalf("problem message = %q, want directive error", loadErr.Problems[0].Message)
			}
		})
	}
}

func TestLoadIgnoresDirectiveTextInStringsAndDollarQuotes(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		"m/0001_string.up.sql": &fstest.MapFile{Data: []byte("SELECT '-- migration: destructive';\nSELECT 1;")},
		"m/0002_dollar.up.sql": &fstest.MapFile{Data: []byte("SELECT $body$\n-- Migration: destructive\n-- migration: foreign-keys-off\n$body$;")},
	}
	set, err := migration.Load(files, "m")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, item := range set.Migrations() {
		if item.Up.Destructive || item.Up.ForeignKeysOff {
			t.Fatalf("directive text inside a quoted string was parsed: %+v", item.Up)
		}
	}
}

func TestLoadRefusesTransactionControlInNoTransactionScript(t *testing.T) {
	t.Parallel()

	statements := []string{
		"BEGIN;",
		"begin;",
		"START TRANSACTION;",
		"COMMIT;",
		"END;",
		"ROLLBACK;",
		"ABORT;",
		"SAVEPOINT one;",
		"RELEASE SAVEPOINT one;",
		"PREPARE TRANSACTION 'p1';",
		"/* lead */\nBEGIN;",
	}
	for _, statement := range statements {
		files := fstest.MapFS{
			"m/0001_nontx.up.sql": &fstest.MapFile{Data: []byte("-- migration: no-transaction\n" + statement)},
		}
		_, err := migration.Load(files, "m")
		if _, ok := errors.AsType[*migration.LoadError](err); !ok {
			t.Errorf("%q: error = %v, want *LoadError", statement, err)
		}
	}

	allowed := fstest.MapFS{
		"m/0001_select.up.sql": &fstest.MapFile{Data: []byte("-- migration: no-transaction\nSELECT 'BEGIN';")},
	}
	if _, err := migration.Load(allowed, "m"); err != nil {
		t.Fatalf("no-transaction SELECT of a quoted transaction word: %v", err)
	}
}

func TestLoadSkipsLeadingEmptyStatementsBeforeTransactionWords(t *testing.T) {
	t.Parallel()

	refused := []string{
		"; BEGIN;",
		";;; BEGIN;",
		";  ;\n-- comment\n  ; /* block */\nSTART TRANSACTION;",
		"; -- comment\n; COMMIT;",
		";;;\n/* lead */\nSAVEPOINT one;",
	}
	for _, statement := range refused {
		files := fstest.MapFS{
			"m/0001_nontx.up.sql": &fstest.MapFile{Data: []byte("-- migration: no-transaction\n" + statement)},
		}
		_, err := migration.Load(files, "m")
		if _, ok := errors.AsType[*migration.LoadError](err); !ok {
			t.Errorf("%q: error = %v, want *LoadError", statement, err)
		}
	}

	allowed := []string{
		";\nSELECT 1;",
		";;;\n-- comment\n/* block */ SELECT 1;",
	}
	for _, script := range allowed {
		files := fstest.MapFS{
			"m/0001_select.up.sql": &fstest.MapFile{Data: []byte("-- migration: no-transaction\n" + script)},
		}
		if _, err := migration.Load(files, "m"); err != nil {
			t.Errorf("%q: Load: %v", script, err)
		}
	}
}

func TestLoadDestructiveMatchesWholeWords(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		"m/0001_words.up.sql":    &fstest.MapFile{Data: []byte("CREATE TABLE items (id INTEGER, deleted_at TEXT, dropdown TEXT);")},
		"m/0002_delete.up.sql":   &fstest.MapFile{Data: []byte("DELETE FROM items WHERE id = 1;")},
		"m/0003_comment.up.sql":  &fstest.MapFile{Data: []byte("-- DROP TABLE later\nSELECT 1;")},
		"m/0004_truncate.up.sql": &fstest.MapFile{Data: []byte("TRUNCATE items;")},
	}
	set, err := migration.Load(files, "m")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	migrations := set.Migrations()
	if migrations[0].Up.Destructive {
		t.Fatal("deleted_at/dropdown marked destructive")
	}
	if !migrations[1].Up.Destructive {
		t.Fatal("DELETE statement was not destructive")
	}
	if !migrations[2].Up.Destructive {
		t.Fatal("DROP in a comment was not destructive")
	}
	if !migrations[3].Up.Destructive {
		t.Fatal("TRUNCATE statement was not destructive")
	}
}

func TestLoadStripsByteOrderMarkFromSQLAndChecksum(t *testing.T) {
	t.Parallel()

	bomFiles := fstest.MapFS{
		"m/0001_off.up.sql": &fstest.MapFile{Data: []byte("\ufeff-- migration: foreign-keys-off\nSELECT 1;\n")},
	}
	plainFiles := fstest.MapFS{
		"m/0001_off.up.sql": &fstest.MapFile{Data: []byte("-- migration: foreign-keys-off\nSELECT 1;\n")},
	}
	bomSet, err := migration.Load(bomFiles, "m")
	if err != nil {
		t.Fatalf("Load BOM: %v", err)
	}
	plainSet, err := migration.Load(plainFiles, "m")
	if err != nil {
		t.Fatalf("Load plain: %v", err)
	}
	bomMigration := bomSet.Migrations()[0]
	plainMigration := plainSet.Migrations()[0]
	if bomMigration.Checksum != plainMigration.Checksum {
		t.Fatalf("BOM checksum %s differs from plain checksum %s", bomMigration.Checksum, plainMigration.Checksum)
	}
	if strings.HasPrefix(bomMigration.Up.SQL, "\ufeff") {
		t.Fatal("BOM was kept in Script.SQL")
	}
	if !bomMigration.Up.ForeignKeysOff {
		t.Fatal("directive after BOM was ignored")
	}
}

func TestLoadRefusesNestedAndUnterminatedBlockComments(t *testing.T) {
	t.Parallel()

	t.Run("nested", func(t *testing.T) {
		files := fstest.MapFS{
			"m/0001_nested.up.sql": &fstest.MapFile{Data: []byte("/* a /* b */\n-- migration: foreign-keys-off\nDROP TABLE p;")},
		}
		_, err := migration.Load(files, "m")
		loadErr, ok := errors.AsType[*migration.LoadError](err)
		if !ok {
			t.Fatalf("error = %v, want *LoadError", err)
		}
		if len(loadErr.Problems) == 0 {
			t.Fatal("nested block comment produced no problem")
		}
		problem := loadErr.Problems[0]
		if problem.Line != 1 || !strings.Contains(problem.Message, "nested") {
			t.Fatalf("problem = %+v, want nested block comment at line 1", problem)
		}
	})
	t.Run("nested on later line", func(t *testing.T) {
		files := fstest.MapFS{
			"m/0001_later.up.sql": &fstest.MapFile{Data: []byte("/* first\n/* nested */\nSELECT 1;")},
		}
		_, err := migration.Load(files, "m")
		loadErr, ok := errors.AsType[*migration.LoadError](err)
		if !ok {
			t.Fatalf("error = %v, want *LoadError", err)
		}
		if len(loadErr.Problems) == 0 {
			t.Fatal("nested block comment on line 2 produced no problem")
		}
		problem := loadErr.Problems[0]
		if problem.Line != 2 || !strings.Contains(problem.Message, "nested") {
			t.Fatalf("problem = %+v, want nested block comment at line 2", problem)
		}
	})
	t.Run("unterminated", func(t *testing.T) {
		files := fstest.MapFS{
			"m/0001_open.up.sql": &fstest.MapFile{Data: []byte("SELECT 1;\n/* never ends\nSELECT 2;")},
		}
		_, err := migration.Load(files, "m")
		loadErr, ok := errors.AsType[*migration.LoadError](err)
		if !ok {
			t.Fatalf("error = %v, want *LoadError", err)
		}
		if len(loadErr.Problems) == 0 {
			t.Fatal("unterminated block comment produced no problem")
		}
		problem := loadErr.Problems[0]
		if problem.Line != 2 || !strings.Contains(problem.Message, "unterminated") {
			t.Fatalf("problem = %+v, want unterminated block comment at line 2", problem)
		}
	})
	t.Run("quoted strings and dollar bodies are not comments", func(t *testing.T) {
		files := fstest.MapFS{
			"m/0001_quoted.up.sql": &fstest.MapFile{Data: []byte("SELECT '/* a /* b */', '/*';\nSELECT $body$/* a /* b */$body$;")},
		}
		if _, err := migration.Load(files, "m"); err != nil {
			t.Fatalf("block comment text inside quotes was rejected: %v", err)
		}
	})
}

func TestLoadReportsEveryProblemInOneError(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		"m/0001_a.up.sql":        &fstest.MapFile{Data: []byte("CREATE TABLE a (id INT);")},
		"m/0001_b.up.sql":        &fstest.MapFile{Data: []byte("CREATE TABLE b (id INT);")},
		"m/0001_a.down.sql":      &fstest.MapFile{Data: []byte("DROP TABLE a;")},
		"m/0002_orphan.down.sql": &fstest.MapFile{Data: []byte("DROP TABLE orphan;")},
		"m/0003_empty.up.sql":    &fstest.MapFile{Data: []byte("-- only a comment\n")},
		"m/bad-name.sql":         &fstest.MapFile{Data: []byte("SELECT 1;")},
		"m/0004_unknown.up.sql":  &fstest.MapFile{Data: []byte("-- migration: sideways\nSELECT 1;")},
	}
	_, err := migration.Load(files, "m")
	loadErr, ok := errors.AsType[*migration.LoadError](err)
	if !ok {
		t.Fatalf("error = %v, want *LoadError", err)
	}
	_ = loadErr
	text := err.Error()
	for _, want := range []string{
		"duplicate", "different names", "down without up", "empty",
		"invalid migration file name", "unknown directive",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("error %q does not mention %q", text, want)
		}
	}
}
