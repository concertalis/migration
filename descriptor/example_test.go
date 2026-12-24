package descriptor_test

import (
	"fmt"
	"testing/fstest"

	"github.com/concertalis/migration/descriptor"
)

func ExampleExport() {
	files := fstest.MapFS{
		"migrations/0001_create_users.up.sql": &fstest.MapFile{
			Data: []byte("CREATE TABLE users (id INTEGER PRIMARY KEY);"),
		},
		"migrations/0002_add_email.up.sql": &fstest.MapFile{
			Data: []byte("ALTER TABLE users ADD COLUMN email TEXT;"),
		},
	}
	graph, err := descriptor.Export(files, "migrations")
	if err != nil {
		panic(err)
	}
	for _, node := range graph.Nodes {
		fmt.Printf("%s %s %s\n", node.ID, node.Kind, node.Name)
	}
	// Output:
	// migration:1 migration create_users
	// migration:2 migration add_email
}
