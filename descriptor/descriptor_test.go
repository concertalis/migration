package descriptor_test

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/concertalis/migration"
	"github.com/concertalis/migration/descriptor"
)

var update = flag.Bool("update", false, "update golden files")

func sampleFiles() fstest.MapFS {
	return fstest.MapFS{
		"migrations/0001_create_users.up.sql": &fstest.MapFile{
			Data: []byte("CREATE TABLE users (id INTEGER PRIMARY KEY);"),
		},
		"migrations/0002_add_email.up.sql": &fstest.MapFile{
			Data: []byte("ALTER TABLE users ADD COLUMN email TEXT;"),
		},
		"migrations/0002_add_email.down.sql": &fstest.MapFile{
			Data: []byte("ALTER TABLE users DROP COLUMN email;"),
		},
		"migrations/0010_add_posts.up.sql": &fstest.MapFile{
			Data: []byte("CREATE TABLE posts (id INTEGER PRIMARY KEY);\nINSERT INTO missing_table VALUES (1);"),
		},
	}
}

func TestExportGolden(t *testing.T) {
	t.Parallel()

	graph, err := descriptor.Export(sampleFiles(), "migrations")
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	got, err := graph.JSON()
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if *update {
		if mkdirErr := os.MkdirAll("testdata", 0o755); mkdirErr != nil {
			t.Fatalf("create testdata: %v", mkdirErr)
		}
		if writeErr := os.WriteFile(filepath.Join("testdata", "migrations.golden.json"), got, 0o644); writeErr != nil {
			t.Fatalf("write golden: %v", writeErr)
		}
	}
	want, err := os.ReadFile(filepath.Join("testdata", "migrations.golden.json"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("graph does not match golden\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestExportJSONIsByteStable(t *testing.T) {
	t.Parallel()

	firstGraph, err := descriptor.Export(sampleFiles(), "migrations")
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	secondGraph, err := descriptor.Export(sampleFiles(), "migrations")
	if err != nil {
		t.Fatalf("Export again: %v", err)
	}
	first, err := firstGraph.JSON()
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	second, err := secondGraph.JSON()
	if err != nil {
		t.Fatalf("JSON again: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("graph JSON is not byte-stable")
	}
}

func TestExportNodesMatchLoaderAndDoNotRunSQL(t *testing.T) {
	t.Parallel()

	files := sampleFiles()
	set, err := migration.Load(files, "migrations")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	graph, err := descriptor.Export(files, "migrations")
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if graph.SchemaVersion != descriptor.SchemaVersion {
		t.Fatalf("graph schema version = %d, want %d", graph.SchemaVersion, descriptor.SchemaVersion)
	}
	if graph.Revision == "" {
		t.Fatal("graph revision is empty")
	}
	items := set.Migrations()
	if len(graph.Nodes) != len(items) {
		t.Fatalf("nodes = %d, want %d", len(graph.Nodes), len(items))
	}
	for index, item := range items {
		node := graph.Nodes[index]
		if node.ID != fmt.Sprintf("migration:%d", item.Version) {
			t.Errorf("node %d ID = %q, want migration:%d", index, node.ID, item.Version)
		}
		if node.Kind != "migration" {
			t.Errorf("node %q kind = %q, want migration", node.ID, node.Kind)
		}
		if node.Name != item.Name {
			t.Errorf("node %q name = %q, want %q", node.ID, node.Name, item.Name)
		}
		if node.SchemaVersion != descriptor.SchemaVersion {
			t.Errorf("node %q schema version = %d", node.ID, node.SchemaVersion)
		}
		if node.SourceSpan.File != item.Up.File || node.SourceSpan.StartLine != 1 {
			t.Errorf("node %q source span = %+v, want %s line 1", node.ID, node.SourceSpan, item.Up.File)
		}
		if node.Confidence != "declared" {
			t.Errorf("node %q confidence = %q, want declared", node.ID, node.Confidence)
		}
		if node.Evidence != "sha256:"+item.Checksum {
			t.Errorf("node %q evidence = %q, want sha256:%s", node.ID, node.Evidence, item.Checksum)
		}
	}
	if len(graph.Edges) != 0 {
		t.Fatalf("edges = %+v, want none without a file-declared edge", graph.Edges)
	}
}

func TestExportPropagatesLoadError(t *testing.T) {
	t.Parallel()

	files := fstest.MapFS{
		"migrations/0001_first.up.sql": &fstest.MapFile{Data: []byte("SELECT 1;")},
		"migrations/0001_second.up.sql": &fstest.MapFile{
			Data: []byte("SELECT 2;"),
		},
	}
	_, err := descriptor.Export(files, "migrations")
	loadErr, ok := errors.AsType[*migration.LoadError](err)
	if !ok {
		t.Fatalf("error = %v, want *migration.LoadError", err)
	}
	if len(loadErr.Problems) == 0 {
		t.Fatal("load error has no problems")
	}
}

func TestGraphJSONValidates(t *testing.T) {
	t.Parallel()

	base, err := descriptor.Export(sampleFiles(), "migrations")
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	//nolint:govet // fieldalignment: table fields read together.
	type graphEditCase struct {
		name string
		edit func(*descriptor.Graph)
	}
	cases := []graphEditCase{
		{"wrong schema version", func(g *descriptor.Graph) { g.SchemaVersion = 2 }},
		{"empty revision", func(g *descriptor.Graph) { g.Revision = "" }},
		{"wrong kind", func(g *descriptor.Graph) { g.Nodes[0].Kind = "symbol" }},
		{"wrong id prefix", func(g *descriptor.Graph) { g.Nodes[0].ID = "symbol:1" }},
		{"empty name", func(g *descriptor.Graph) { g.Nodes[0].Name = "" }},
		{"empty span file", func(g *descriptor.Graph) { g.Nodes[0].SourceSpan.File = "" }},
		{"zero start line", func(g *descriptor.Graph) { g.Nodes[0].SourceSpan.StartLine = 0 }},
		{"wrong node schema version", func(g *descriptor.Graph) { g.Nodes[0].SchemaVersion = 2 }},
		{"wrong confidence", func(g *descriptor.Graph) { g.Nodes[0].Confidence = "inferred" }},
		{"empty evidence", func(g *descriptor.Graph) { g.Nodes[0].Evidence = "" }},
		{"duplicate node", func(g *descriptor.Graph) { g.Nodes = append(g.Nodes, g.Nodes[0]) }},
		{"edge with missing endpoint", func(g *descriptor.Graph) {
			g.Edges = append(g.Edges, descriptor.Edge{
				From:       g.Nodes[0].ID,
				Kind:       "references",
				To:         "migration:999",
				Confidence: "declared",
				Evidence:   "missing migration",
			})
		}},
	}
	for _, tc := range cases {
		graph := base
		graph.Nodes = append([]descriptor.Node(nil), base.Nodes...)
		graph.Edges = append([]descriptor.Edge(nil), base.Edges...)
		tc.edit(&graph)
		if _, err := graph.JSON(); err == nil {
			t.Errorf("%s: got nil error", tc.name)
		}
	}
	if _, err := base.JSON(); err != nil {
		t.Fatalf("valid graph JSON: %v", err)
	}
}

func TestNodeKindMatchesIntelligenceADR(t *testing.T) {
	t.Parallel()

	graph, err := descriptor.Export(sampleFiles(), "migrations")
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	for _, node := range graph.Nodes {
		if node.Kind != "migration" {
			t.Fatalf("node %q kind = %q, want migration", node.ID, node.Kind)
		}
	}

	adrPath := filepath.Join("..", "..", "intelligence", "docs", "adr", "0001-public-contract.md")
	adr, err := os.ReadFile(adrPath)
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("%s is not checked out; the cross-repo kind check needs the sibling", adrPath)
	}
	if err != nil {
		t.Fatalf("read intelligence ADR: %v", err)
	}
	for _, want := range []string{
		"NodeMigration",
		"twenty-six node kinds",
		"twenty edge kinds",
	} {
		if !bytes.Contains(adr, []byte(want)) {
			t.Errorf("intelligence ADR does not state %q", want)
		}
	}

	schemaPath := filepath.Join("..", "..", "intelligence", "schema.go")
	schema, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read intelligence schema: %v", err)
	}
	if !bytes.Contains(schema, []byte(`NodeMigration        NodeKind = "migration"`)) {
		t.Error("intelligence schema does not define NodeMigration as migration")
	}
}
