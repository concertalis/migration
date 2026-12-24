package sqltest_test

import (
	"context"
	"fmt"
	"testing/fstest"

	"github.com/concertalis/console"
	"github.com/concertalis/migration"
	"github.com/concertalis/migration/command"
	"github.com/concertalis/persistence/sqlite"
)

func exampleSet() *migration.Set {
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
	return set
}

func Example_plan() {
	db, err := sqlite.OpenMemory()
	if err != nil {
		panic(err)
	}
	defer func() { _ = db.Close() }()
	runner, err := migration.New(db, sqlite.Dialect(), exampleSet())
	if err != nil {
		panic(err)
	}
	plan, err := runner.Plan(context.Background(), migration.Up())
	if err != nil {
		panic(err)
	}
	fmt.Println("direction:", plan.Direction)
	for _, step := range plan.Steps {
		fmt.Printf("%d %s %s\n", step.Version, step.Name, step.Direction)
	}
	// Output:
	// direction: up
	// 1 create_users up
	// 2 add_name up
}

func Example_apply() {
	db, err := sqlite.OpenMemory()
	if err != nil {
		panic(err)
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	runner, err := migration.New(db, sqlite.Dialect(), exampleSet())
	if err != nil {
		panic(err)
	}
	plan, err := runner.Plan(ctx, migration.Up())
	if err != nil {
		panic(err)
	}
	report, err := runner.Apply(ctx, plan)
	if err != nil {
		panic(err)
	}
	fmt.Println("completed:", len(report.Steps))
	status, err := runner.Status(ctx)
	if err != nil {
		panic(err)
	}
	for _, entry := range status.Entries {
		fmt.Printf("%d %s %s\n", entry.Version, entry.Name, entry.State)
	}
	// Output:
	// completed: 2
	// 1 create_users applied
	// 2 add_name applied
}

func Example_commandWaiter() {
	db, err := sqlite.OpenMemory()
	if err != nil {
		panic(err)
	}
	defer func() { _ = db.Close() }()
	set := exampleSet()
	open := func(ctx context.Context, opts ...migration.Option) (*migration.Runner, error) {
		return migration.New(db, sqlite.Dialect(), set, opts...)
	}
	root, waiter := command.Database(open)
	result := console.Run(context.Background(), root, []string{"migrate"}, console.RunOptions{
		Mode:   console.Machine,
		Format: console.FormatJSON,
	})
	// When console.Run returns because its context was cancelled, call
	// waiter.Wait() before the program exits so the handler can finish cleaning
	// up. It is safe to call after any Run, successful or not.
	waiter.Wait()
	fmt.Println(result.ExitCode, result.OK())
	// Output:
	// 0 ok true
}
