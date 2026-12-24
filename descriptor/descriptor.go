// Package descriptor exports migration files as an intelligence graph
// document. It reads files through the migration loader, never opens a
// database and never runs SQL.
package descriptor

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

	"github.com/concertalis/migration"
)

// SchemaVersion is the graph schema version this package writes.
const SchemaVersion = 1

const (
	nodeKindMigration  = "migration"
	confidenceDeclared = "declared"
)

// SourceSpan names the migration file that declared a node. A zero span means
// the declaration site is unknown.
type SourceSpan struct {
	File        string
	StartLine   uint32
	StartColumn uint32
	EndLine     uint32
	EndColumn   uint32
}

// Node is one graph node in the exported document.
//
//nolint:govet // fieldalignment: wire field order is the contract.
type Node struct {
	ID            string
	Kind          string
	Name          string
	SourceSpan    SourceSpan
	SchemaVersion int
	Confidence    string
	Evidence      string
}

// Edge is one declared relationship with its evidence.
type Edge struct {
	From       string
	Kind       string
	To         string
	Confidence string
	Evidence   string
}

// Graph is one deterministic descriptor export.
type Graph struct {
	Revision      string
	Nodes         []Node
	Edges         []Edge
	SchemaVersion int
}

// Export projects the migration files in dir onto the intelligence graph.
//
// Every migration becomes one node of kind migration with the ID
// migration:<version>, the up file as its source span, schema_version and the
// normalized SHA-256 checksum as evidence. Nodes stay in numeric version
// order. Migration files declare no explicit ordering edge, so Edges is empty;
// no database is opened and no SQL runs.
func Export(files fs.FS, dir string) (Graph, error) {
	set, err := migration.Load(files, dir)
	if err != nil {
		return Graph{}, fmt.Errorf("descriptor: %w", err)
	}
	items := set.Migrations()
	nodes := make([]Node, 0, len(items))
	for _, item := range items {
		nodes = append(nodes, Node{
			ID:            "migration:" + strconv.FormatInt(item.Version, 10),
			Kind:          nodeKindMigration,
			Name:          item.Name,
			SourceSpan:    SourceSpan{File: item.Up.File, StartLine: 1},
			SchemaVersion: SchemaVersion,
			Confidence:    confidenceDeclared,
			Evidence:      "sha256:" + item.Checksum,
		})
	}
	graph := Graph{
		SchemaVersion: SchemaVersion,
		Nodes:         nodes,
		Edges:         []Edge{},
	}
	graph.Revision = graphRevision(graph.Nodes, graph.Edges)
	return graph, nil
}

func graphRevision(nodes []Node, edges []Edge) string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "schema=%d\n", SchemaVersion)
	for _, node := range nodes {
		_, _ = fmt.Fprintf(hash, "node|%s|%s|%s|%d|%s|%d|%d|%d|%d|%s|%s\n",
			node.ID, node.Kind, node.Name, node.SchemaVersion, node.SourceSpan.File,
			node.SourceSpan.StartLine, node.SourceSpan.StartColumn, node.SourceSpan.EndLine, node.SourceSpan.EndColumn,
			node.Confidence, node.Evidence)
	}
	for _, edge := range edges {
		_, _ = fmt.Fprintf(hash, "edge|%s|%s|%s|%s|%s\n", edge.From, edge.Kind, edge.To, edge.Confidence, edge.Evidence)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func validateNodeID(id string) error {
	prefix, subject, ok := strings.Cut(id, ":")
	if !ok {
		return errors.New("want <kind>:<subject>")
	}
	if prefix != nodeKindMigration {
		return fmt.Errorf("prefix %q is not %q", prefix, nodeKindMigration)
	}
	version, err := strconv.ParseInt(subject, 10, 64)
	if err != nil || version < 1 {
		return errors.New("subject must be a positive migration version")
	}
	return nil
}

func (s SourceSpan) validate() error {
	if s.File == "" {
		if s.StartLine == 0 && s.StartColumn == 0 && s.EndLine == 0 && s.EndColumn == 0 {
			return nil
		}
		return errors.New("positions need a file")
	}
	if s.StartLine == 0 {
		return errors.New("start_line must be at least 1")
	}
	if s.EndLine == 0 {
		if s.EndColumn != 0 {
			return errors.New("end_column needs an end_line")
		}
		return nil
	}
	if s.EndLine < s.StartLine {
		return errors.New("end_line must be at or after start_line")
	}
	if s.EndLine == s.StartLine && s.StartColumn != 0 && s.EndColumn != 0 && s.EndColumn < s.StartColumn {
		return errors.New("end_column must be at or after start_column")
	}
	return nil
}

func (g Graph) validate() error {
	if g.SchemaVersion != SchemaVersion {
		return fmt.Errorf("descriptor: graph schema_version %d is not %d", g.SchemaVersion, SchemaVersion)
	}
	if strings.TrimSpace(g.Revision) == "" {
		return errors.New("descriptor: graph revision must not be empty")
	}
	nodes := make(map[string]struct{}, len(g.Nodes))
	for _, node := range g.Nodes {
		if node.SchemaVersion != SchemaVersion {
			return fmt.Errorf("descriptor: node %q schema_version %d is not %d", node.ID, node.SchemaVersion, SchemaVersion)
		}
		if node.Kind != nodeKindMigration {
			return fmt.Errorf("descriptor: node %q has unknown kind %q", node.ID, node.Kind)
		}
		if err := validateNodeID(node.ID); err != nil {
			return fmt.Errorf("descriptor: node %q id: %w", node.ID, err)
		}
		if strings.TrimSpace(node.Name) == "" {
			return fmt.Errorf("descriptor: node %q has no name", node.ID)
		}
		if strings.TrimSpace(node.SourceSpan.File) == "" {
			return fmt.Errorf("descriptor: node %q has no source file", node.ID)
		}
		if err := node.SourceSpan.validate(); err != nil {
			return fmt.Errorf("descriptor: node %q span: %w", node.ID, err)
		}
		if node.Confidence != confidenceDeclared {
			return fmt.Errorf("descriptor: node %q confidence %q is not declared", node.ID, node.Confidence)
		}
		if strings.TrimSpace(node.Evidence) == "" {
			return fmt.Errorf("descriptor: node %q has no evidence", node.ID)
		}
		if _, ok := nodes[node.ID]; ok {
			return fmt.Errorf("descriptor: duplicate node %q", node.ID)
		}
		nodes[node.ID] = struct{}{}
	}
	for _, edge := range g.Edges {
		if strings.TrimSpace(edge.From) == "" || strings.TrimSpace(edge.To) == "" {
			return errors.New("descriptor: edge must name both endpoints")
		}
		if _, ok := nodes[edge.From]; !ok {
			return fmt.Errorf("descriptor: edge %q -> %q names missing node %q", edge.From, edge.To, edge.From)
		}
		if _, ok := nodes[edge.To]; !ok {
			return fmt.Errorf("descriptor: edge %q -> %q names missing node %q", edge.From, edge.To, edge.To)
		}
		if strings.TrimSpace(edge.Kind) == "" {
			return fmt.Errorf("descriptor: edge %q has no kind", edge.From+" -> "+edge.To)
		}
		if edge.Confidence != confidenceDeclared {
			return fmt.Errorf("descriptor: edge %q confidence %q is not declared", edge.From+" -> "+edge.To, edge.Confidence)
		}
		if strings.TrimSpace(edge.Evidence) == "" {
			return fmt.Errorf("descriptor: edge %q has no evidence", edge.From+" -> "+edge.To)
		}
	}
	return nil
}
