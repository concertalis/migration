package migration_test

import (
	"fmt"
	"testing/fstest"

	"github.com/concertalis/migration"
)

func ExampleLoad() {
	files := fstest.MapFS{
		"migrations/0001_create_users.up.sql": &fstest.MapFile{
			Data: []byte("CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT NOT NULL);"),
		},
		"migrations/0002_add_name.up.sql": &fstest.MapFile{
			Data: []byte("ALTER TABLE users ADD COLUMN name TEXT;"),
		},
		"migrations/0002_add_name.down.sql": &fstest.MapFile{
			Data: []byte("ALTER TABLE users DROP COLUMN name;"),
		},
	}
	set, err := migration.Load(files, "migrations")
	if err != nil {
		panic(err)
	}
	for _, item := range set.Migrations() {
		fmt.Printf("%d %s down=%t\n", item.Version, item.Name, item.Down != nil)
	}
	// Output:
	// 1 create_users down=false
	// 2 add_name down=true
}
