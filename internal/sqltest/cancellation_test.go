package sqltest_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/concertalis/migration"
	"github.com/concertalis/persistence"
)

type sliceCause []string

func (c sliceCause) Error() string {
	return "slice cause: " + strings.Join(c, ",")
}

type boxedCause struct {
	value any
}

func (c boxedCause) Error() string {
	return fmt.Sprintf("boxed cause: %v", c.value)
}

func waitForIdlePool(t *testing.T, db *sql.DB) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for db.Stats().InUse != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
}

func TestCancelledStepReportsContextErrorOnce(t *testing.T) {
	causes := []struct {
		cause error
		as    func(t *testing.T, err error)
		name  string
	}{
		{
			name:  "comparable",
			cause: errors.New("test cancellation cause"),
		},
		{
			name:  "uncomparable slice type",
			cause: sliceCause{"first", "second"},
			as: func(t *testing.T, err error) {
				t.Helper()
				var got sliceCause
				if !errors.As(err, &got) || !reflect.DeepEqual(got, sliceCause{"first", "second"}) {
					t.Fatalf("errors.As did not find the slice cause, got %#v", got)
				}
			},
		},
		{
			name:  "comparable type holding uncomparable value",
			cause: boxedCause{value: []string{"first", "second"}},
			as: func(t *testing.T, err error) {
				t.Helper()
				var got boxedCause
				if !errors.As(err, &got) || !reflect.DeepEqual(got.value, []string{"first", "second"}) {
					t.Fatalf("errors.As did not find the boxed cause, got %#v", got)
				}
			},
		},
	}
	for _, tc := range causes {
		t.Run(tc.name, func(t *testing.T) {
			eachBackend(t, func(t *testing.T, name string, db *sql.DB, dialect persistence.Dialect) {
				set := makeSet(t, map[string]string{
					"0001_long.up.sql": longStepSQL(name, 5),
				})
				runner := newRunner(t, db, dialect, set)
				plan := mustPlan(t, runner, migration.Up())
				ctx, cancel := context.WithCancelCause(context.Background())
				go func() {
					time.Sleep(150 * time.Millisecond)
					cancel(tc.cause)
				}()
				_, err := runner.Apply(ctx, plan)
				if err == nil {
					t.Fatal("cancelled Apply succeeded")
				}
				// database/sql's transaction watcher may still be closing the
				// canceled connection after Apply returns; wait for the pool to
				// settle before the helper checks for connections in use.
				waitForIdlePool(t, db)
				text := err.Error()
				if count := strings.Count(text, "context canceled"); count != 1 {
					t.Fatalf("context canceled appears %d times in %q, want once", count, text)
				}
				if count := strings.Count(text, tc.cause.Error()); count != 1 {
					t.Fatalf("cause appears %d times in %q, want once", count, text)
				}
				if strings.Contains(text, "session reset after failed step") {
					t.Fatalf("cancelled step error %q reports a session reset failure", text)
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("error %v does not match context.Canceled", err)
				}
				if !errors.Is(err, tc.cause) {
					t.Fatalf("error %v does not match the context cause", err)
				}
				if tc.as != nil {
					tc.as(t, err)
				}
				stepErr, ok := errors.AsType[*migration.StepError](err)
				if !ok || stepErr.Unwrap() == nil {
					t.Fatalf("error %v does not keep the step's underlying error", err)
				}
			})
		})
	}
}
