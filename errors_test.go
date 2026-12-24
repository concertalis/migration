package migration

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

type listErr []string

func (e listErr) Error() string {
	return "list: " + strings.Join(e, ",")
}

type boxedErr struct {
	value any
}

func (e boxedErr) Error() string {
	return fmt.Sprintf("boxed: %v", e.value)
}

func TestContextErrorRendersUncomparableCausesSafely(t *testing.T) {
	t.Parallel()

	causes := []struct {
		cause error
		as    func(t *testing.T, err error)
		name  string
	}{
		{
			name:  "uncomparable slice type",
			cause: listErr{"first", "second"},
			as: func(t *testing.T, err error) {
				t.Helper()
				var got listErr
				if !errors.As(err, &got) || !reflect.DeepEqual(got, listErr{"first", "second"}) {
					t.Fatalf("errors.As did not find %v, got %#v", listErr{"first", "second"}, got)
				}
			},
		},
		{
			name:  "comparable type holding uncomparable value",
			cause: boxedErr{value: []string{"first", "second"}},
			as: func(t *testing.T, err error) {
				t.Helper()
				var got boxedErr
				if !errors.As(err, &got) || !reflect.DeepEqual(got.value, []string{"first", "second"}) {
					t.Fatalf("errors.As did not find boxed cause, got %#v", got)
				}
			},
		},
	}
	for _, tc := range causes {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			cancel(tc.cause)
			wrapped := fmt.Errorf("layer: %w", context.Cause(ctx))
			joined := errors.Join(wrapped, ctx.Err(), context.Cause(ctx))
			err := contextError(joined, ctx.Err(), context.Cause(ctx))
			text := err.Error()
			if count := strings.Count(text, "context canceled"); count != 1 {
				t.Fatalf("context canceled appears %d times in %q, want once", count, text)
			}
			if count := strings.Count(text, tc.cause.Error()); count != 1 {
				t.Fatalf("cause appears %d times in %q, want once", count, text)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error %v does not match context.Canceled", err)
			}
			if !errors.Is(err, tc.cause) {
				t.Fatalf("error %v does not match the context cause", err)
			}
			if errors.Is(err, boxedErr{value: []string{"other"}}) {
				t.Fatalf("error %v matches an unrelated boxed cause", err)
			}
			if errors.Is(err, listErr{"other"}) {
				t.Fatalf("error %v matches an unrelated slice cause", err)
			}
			tc.as(t, err)
		})
	}
}
