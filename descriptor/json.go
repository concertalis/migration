package descriptor

import (
	"bytes"
	"encoding/json/jsontext"
	"fmt"
)

// JSON renders the graph as one ordered object with schema_version, revision,
// nodes and edges. Two renders of the same graph produce the same bytes.
func (g Graph) JSON() ([]byte, error) {
	if err := g.validate(); err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	encoder := jsontext.NewEncoder(&buffer, jsontext.WithIndent("  "))
	if err := encoder.WriteToken(jsontext.BeginObject); err != nil {
		return nil, fmt.Errorf("descriptor: render graph: %w", err)
	}
	if err := writeIntField(encoder, "schema_version", int64(g.SchemaVersion)); err != nil {
		return nil, err
	}
	if err := writeStringField(encoder, "revision", g.Revision); err != nil {
		return nil, err
	}
	if err := encoder.WriteToken(jsontext.String("nodes")); err != nil {
		return nil, fmt.Errorf("descriptor: render graph: %w", err)
	}
	if err := encoder.WriteToken(jsontext.BeginArray); err != nil {
		return nil, fmt.Errorf("descriptor: render graph: %w", err)
	}
	for _, node := range g.Nodes {
		if err := writeNode(encoder, node); err != nil {
			return nil, err
		}
	}
	if err := encoder.WriteToken(jsontext.EndArray); err != nil {
		return nil, fmt.Errorf("descriptor: render graph: %w", err)
	}
	if err := encoder.WriteToken(jsontext.String("edges")); err != nil {
		return nil, fmt.Errorf("descriptor: render graph: %w", err)
	}
	if err := encoder.WriteToken(jsontext.BeginArray); err != nil {
		return nil, fmt.Errorf("descriptor: render graph: %w", err)
	}
	for _, edge := range g.Edges {
		if err := writeEdge(encoder, edge); err != nil {
			return nil, err
		}
	}
	if err := encoder.WriteToken(jsontext.EndArray); err != nil {
		return nil, fmt.Errorf("descriptor: render graph: %w", err)
	}
	if err := encoder.WriteToken(jsontext.EndObject); err != nil {
		return nil, fmt.Errorf("descriptor: render graph: %w", err)
	}
	buffer.WriteByte('\n')
	return buffer.Bytes(), nil
}

func writeNode(encoder *jsontext.Encoder, node Node) error {
	if err := encoder.WriteToken(jsontext.BeginObject); err != nil {
		return fmt.Errorf("descriptor: render graph: %w", err)
	}
	fields := []struct {
		value string
		name  string
	}{
		{node.ID, "id"},
		{node.Kind, "kind"},
		{node.Name, "name"},
	}
	for _, field := range fields {
		if err := writeStringField(encoder, field.name, field.value); err != nil {
			return err
		}
	}
	if err := writeIntField(encoder, "schema_version", int64(node.SchemaVersion)); err != nil {
		return err
	}
	if err := encoder.WriteToken(jsontext.String("source_span")); err != nil {
		return fmt.Errorf("descriptor: render graph: %w", err)
	}
	if err := encoder.WriteToken(jsontext.BeginObject); err != nil {
		return fmt.Errorf("descriptor: render graph: %w", err)
	}
	if err := writeStringField(encoder, "file", node.SourceSpan.File); err != nil {
		return err
	}
	spanInts := []struct {
		name  string
		value int64
	}{
		{"start_line", int64(node.SourceSpan.StartLine)},
		{"start_column", int64(node.SourceSpan.StartColumn)},
		{"end_line", int64(node.SourceSpan.EndLine)},
		{"end_column", int64(node.SourceSpan.EndColumn)},
	}
	for _, field := range spanInts {
		if err := writeIntField(encoder, field.name, field.value); err != nil {
			return err
		}
	}
	if err := encoder.WriteToken(jsontext.EndObject); err != nil {
		return fmt.Errorf("descriptor: render graph: %w", err)
	}
	if err := writeStringField(encoder, "confidence", node.Confidence); err != nil {
		return err
	}
	if err := writeStringField(encoder, "evidence", node.Evidence); err != nil {
		return err
	}
	if err := encoder.WriteToken(jsontext.EndObject); err != nil {
		return fmt.Errorf("descriptor: render graph: %w", err)
	}
	return nil
}

func writeEdge(encoder *jsontext.Encoder, edge Edge) error {
	if err := encoder.WriteToken(jsontext.BeginObject); err != nil {
		return fmt.Errorf("descriptor: render graph: %w", err)
	}
	fields := []struct {
		value string
		name  string
	}{
		{edge.From, "from"},
		{edge.Kind, "kind"},
		{edge.To, "to"},
		{edge.Confidence, "confidence"},
		{edge.Evidence, "evidence"},
	}
	for _, field := range fields {
		if err := writeStringField(encoder, field.name, field.value); err != nil {
			return err
		}
	}
	if err := encoder.WriteToken(jsontext.EndObject); err != nil {
		return fmt.Errorf("descriptor: render graph: %w", err)
	}
	return nil
}

func writeStringField(encoder *jsontext.Encoder, name, value string) error {
	if err := encoder.WriteToken(jsontext.String(name)); err != nil {
		return fmt.Errorf("descriptor: render graph: %w", err)
	}
	if err := encoder.WriteToken(jsontext.String(value)); err != nil {
		return fmt.Errorf("descriptor: render graph: %w", err)
	}
	return nil
}

func writeIntField(encoder *jsontext.Encoder, name string, value int64) error {
	if err := encoder.WriteToken(jsontext.String(name)); err != nil {
		return fmt.Errorf("descriptor: render graph: %w", err)
	}
	if err := encoder.WriteToken(jsontext.Int(value)); err != nil {
		return fmt.Errorf("descriptor: render graph: %w", err)
	}
	return nil
}
