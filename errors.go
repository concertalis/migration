package migration

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// Direction is the direction of one migration script.
type Direction string

// Migration directions.
const (
	DirectionUp   Direction = "up"
	DirectionDown Direction = "down"
)

// The errors callers and tests can match with errors.Is.
var (
	// ErrEdited reports an applied migration whose file changed.
	ErrEdited = errors.New("migration: applied migration file changed")
	// ErrMissing reports an applied migration whose file is gone.
	ErrMissing = errors.New("migration: applied migration file is missing")
	// ErrOutOfOrder reports a pending version below an applied version.
	ErrOutOfOrder = errors.New("migration: pending version is lower than an applied version")
	// ErrPlanStale reports a plan that no longer fits the history.
	ErrPlanStale = errors.New("migration: plan is stale")
	// ErrUnfinished reports a history row still in state running.
	ErrUnfinished = errors.New("migration: a step is unfinished; it may still be running in another process, so a person must check before using Resolve")
	// ErrNotConfirmed reports a destructive step without confirmation.
	ErrNotConfirmed = errors.New("migration: destructive step needs confirmation")
	// ErrNoDown reports a rollback of a version without a down file.
	ErrNoDown = errors.New("migration: no down file for applied version")
	// ErrLockTimeout reports waiting for the lock past the configured limit.
	ErrLockTimeout = errors.New("migration: lock timeout")
	// ErrNotRunning reports Resolve for a version that is not running.
	ErrNotRunning = errors.New("migration: no running step for version")
	// ErrUnsupportedDB reports a dialect other than sqlite or postgres.
	ErrUnsupportedDB = errors.New("migration: unsupported database dialect")
	// ErrForeignKeysOff reports foreign-keys-off on PostgreSQL.
	ErrForeignKeysOff = errors.New("migration: foreign-keys-off is only supported by SQLite")
)

// StepError names the version, file and direction of a failed step and
// unwraps to its cause, keeping errors.Is and errors.As working.
//
//nolint:govet // fieldalignment: public declaration order mirrors the ADR.
type StepError struct {
	Version   int64
	File      string
	Direction Direction
	Err       error
}

// Error renders the step location and its cause.
func (e *StepError) Error() string {
	if e == nil {
		return "migration: step error"
	}
	file := e.File
	if file == "" {
		file = "unknown file"
	}
	if e.Err == nil {
		return fmt.Sprintf("migration: version %d (%s, %s) failed", e.Version, file, e.Direction)
	}
	return fmt.Sprintf("migration: version %d (%s, %s): %v", e.Version, file, e.Direction, e.Err)
}

// Unwrap returns the cause.
func (e *StepError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func stepError(version int64, file string, direction Direction, err error) *StepError {
	return &StepError{Version: version, File: file, Direction: direction, Err: err}
}

// contextError adds the context error and cause to err only when the chain
// does not already carry them, so a cancellation is reported once while
// errors.Is still reaches the context error, its cause and the driver's error.
func contextError(err error, extras ...error) error {
	errs := make([]error, 0, 1+len(extras))
	if err != nil {
		errs = append(errs, wrapUnsafeCause(err))
	}
	targets := make([]error, 0, len(extras))
	for _, extra := range extras {
		if extra == nil {
			continue
		}
		targets = append(targets, extra)
		duplicate := false
		for _, earlier := range errs {
			if containsError(earlier, extra) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			errs = append(errs, wrapUnsafeCause(extra))
		}
	}
	var combined error
	switch len(errs) {
	case 0:
		return nil
	case 1:
		combined = errs[0]
	default:
		combined = errors.Join(errs...)
	}
	if len(targets) == 0 {
		return combined
	}
	return &dedupedContextError{err: combined, targets: targets}
}

// comparableError reports whether comparing err with == is safe. A type can be
// comparable while a value of it holds an uncomparable dynamic value inside an
// interface field, so the value itself is checked as well as its type.
func comparableError(err error) bool {
	if err == nil {
		return true
	}
	typ := reflect.TypeOf(err)
	if typ == nil || !typ.Comparable() {
		return false
	}
	return reflect.ValueOf(err).Comparable()
}

// sameError compares two errors without panicking on any error type. Values
// Go cannot compare are compared deeply, which keeps errors.Is useful for a
// cancellation cause such as a slice type.
func sameError(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if reflect.TypeOf(a) != reflect.TypeOf(b) {
		return false
	}
	if comparableError(a) {
		//nolint:errorlint // comparability was checked above.
		return a == b
	}
	return a.Error() == b.Error()
}

// containsError is errors.Is without the unsafe == on a target whose dynamic
// value cannot be compared.
func containsError(err, target error) bool {
	if err == nil || target == nil {
		return false
	}
	if sameError(err, target) {
		return true
	}
	if matcher, ok := err.(interface{ Is(error) bool }); ok && matcher.Is(target) {
		return true
	}
	//nolint:errorlint // mirrors errors.Is traversal with safe comparisons.
	switch x := err.(type) {
	case interface{ Unwrap() error }:
		return containsError(x.Unwrap(), target)
	case interface{ Unwrap() []error }:
		for _, child := range x.Unwrap() {
			if containsError(child, target) {
				return true
			}
		}
	}
	return false
}

// safeCauseError holds a wrapped error so errors.Is only compares this
// comparable pointer and asks Is, which traverses the wrapped tree with
// safe comparisons instead of == on a value Go cannot compare. As delegates
// to errors.As, which never compares values, and renderDedupedContext looks
// through the wrapper.
type safeCauseError struct {
	cause error
}

func wrapUnsafeCause(err error) error {
	if err == nil {
		return nil
	}
	return &safeCauseError{cause: err}
}

func (e *safeCauseError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *safeCauseError) Is(target error) bool {
	if e == nil {
		return false
	}
	return containsError(e.cause, target)
}

func (e *safeCauseError) As(target any) bool {
	if e == nil {
		return false
	}
	return errors.As(e.cause, target)
}

// dedupedContextError keeps the full error chain for errors.Is and errors.As
// but renders a context error and its cause only once. The underlying joined
// error can carry the same cancellation through several layers; dropping the
// repeated leaf text keeps a driver error and every wrapper intact.
type dedupedContextError struct {
	err     error
	targets []error
}

func (e *dedupedContextError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return renderDedupedContext(e.err, e.targets, make([]bool, len(e.targets)))
}

func (e *dedupedContextError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func (e *dedupedContextError) Is(target error) bool {
	if e == nil {
		return false
	}
	for _, want := range e.targets {
		if sameError(want, target) {
			return true
		}
	}
	return false
}

func renderDedupedContext(err error, targets []error, seen []bool) string {
	if err == nil {
		return ""
	}
	//nolint:errorlint // safeCauseError is a direct wrapper, not a wrapped target.
	if wrapped, ok := err.(*safeCauseError); ok {
		return renderDedupedContext(wrapped.cause, targets, seen)
	}
	matched := -1
	for index, target := range targets {
		if target == nil || !sameError(err, target) {
			continue
		}
		if seen[index] {
			return ""
		}
		if matched < 0 {
			matched = index
		}
	}
	if matched >= 0 {
		seen[matched] = true
		return err.Error()
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		parts := make([]string, 0, len(multi.Unwrap()))
		for _, child := range multi.Unwrap() {
			if text := renderDedupedContext(child, targets, seen); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		child := single.Unwrap()
		if child == nil {
			return err.Error()
		}
		original := err.Error()
		childOriginal := child.Error()
		childText := renderDedupedContext(child, targets, seen)
		if strings.HasSuffix(original, childOriginal) {
			if childText == "" {
				return ""
			}
			return strings.TrimSuffix(original, childOriginal) + childText
		}
		if childText == "" {
			return ""
		}
		return original
	}
	return err.Error()
}
