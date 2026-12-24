package command_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/concertalis/console"
	"github.com/concertalis/migration"
	"github.com/concertalis/migration/command"
)

func TestDatabaseCommandTreeAndUsage(t *testing.T) {
	calls := 0
	open := func(context.Context, ...migration.Option) (*migration.Runner, error) {
		calls++
		return nil, errors.New("opener must not be called")
	}
	root, waiter := command.Database(open)
	if waiter == nil {
		t.Fatal("Database returned a nil Waiter")
	}
	if err := root.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if root.Name != "database" {
		t.Fatalf("root name = %q, want database", root.Name)
	}
	for _, name := range []string{"status", "plan", "migrate", "rollback", "resolve"} {
		if _, ok := root.Lookup(name); !ok {
			t.Fatalf("missing subcommand %q", name)
		}
	}

	run := func(argv ...string) console.Result {
		t.Helper()
		var stdout, stderr bytes.Buffer
		return console.Run(context.Background(), root, argv, console.RunOptions{
			Mode:   console.Machine,
			Format: console.FormatJSON,
			Stdout: &stdout,
			Stderr: &stderr,
		})
	}

	result := run("migrate", "--allow-destructive")
	if result.ExitCode != console.ExitUnauthorized {
		t.Fatalf("migrate --allow-destructive exit = %v, want unauthorized", result.ExitCode)
	}
	result = run("rollback", "--allow-destructive")
	if result.ExitCode != console.ExitUnauthorized {
		t.Fatalf("rollback --allow-destructive exit = %v, want unauthorized", result.ExitCode)
	}
	result = run("resolve")
	if result.ExitCode != console.ExitUsage {
		t.Fatalf("resolve without arguments exit = %v, want usage", result.ExitCode)
	}
	result = run("status", "--unknown")
	if result.ExitCode != console.ExitUsage {
		t.Fatalf("status --unknown exit = %v, want usage", result.ExitCode)
	}
	if calls != 0 {
		t.Fatalf("opener called %d times for invalid invocations", calls)
	}
	waiter.Wait()
}

type cancelAfterFirstCheck struct {
	calls atomic.Int32
}

func (c *cancelAfterFirstCheck) Deadline() (time.Time, bool) { return time.Time{}, false }

func (c *cancelAfterFirstCheck) Done() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

func (c *cancelAfterFirstCheck) Err() error {
	if c.calls.Add(1) == 1 {
		return nil
	}
	return context.Canceled
}

func (c *cancelAfterFirstCheck) Value(any) any { return nil }

func TestWaiterBlocksHandlerThatStartsAfterWait(t *testing.T) {
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)

	var opens atomic.Int32
	root, waiter := command.Database(func(context.Context, ...migration.Option) (*migration.Runner, error) {
		opens.Add(1)
		return nil, errors.New("opener must not be called")
	})
	var stdout, stderr bytes.Buffer
	result := console.Run(&cancelAfterFirstCheck{}, root, []string{"status"}, console.RunOptions{
		Mode:   console.Machine,
		Format: console.FormatJSON,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if result.OK() {
		t.Fatalf("status succeeded with a canceled context: %+v", result)
	}
	waiter.Wait()
	time.Sleep(20 * time.Millisecond)
	if got := opens.Load(); got != 0 {
		t.Fatalf("opener called %d time(s) after Wait returned", got)
	}
}

func TestDatabaseRejectsBadResolutionWithoutOpening(t *testing.T) {
	calls := 0
	root, _ := command.Database(func(context.Context, ...migration.Option) (*migration.Runner, error) {
		calls++
		return nil, errors.New("opener must not be called")
	})
	var stdout, stderr bytes.Buffer
	result := console.Run(context.Background(), root, []string{"resolve", "1", "sideways"}, console.RunOptions{
		Mode:   console.Machine,
		Format: console.FormatJSON,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if result.ExitCode != console.ExitUsage {
		t.Fatalf("resolve sideways exit = %v, want usage", result.ExitCode)
	}
	if calls != 0 {
		t.Fatalf("opener called %d times", calls)
	}
	if !strings.Contains(stderr.String(), "applied") {
		t.Fatalf("diagnostic = %q, want accepted resolution names", stderr.String())
	}
}
