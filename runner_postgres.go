package migration

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/concertalis/persistence"
)

func (r *Runner) pgReadHistoryReadOnly(ctx context.Context) ([]StatusEntry, error) {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return nil, joinCause(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	schema, err := r.pgSchema(ctx, conn)
	if err != nil {
		return nil, err
	}
	exists, err := r.pgTableExists(ctx, conn, schema)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	return r.pgReadHistory(ctx, conn, schema)
}

func (r *Runner) pgSchema(ctx context.Context, conn *sql.Conn) (string, error) {
	var schema sql.NullString
	if err := conn.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		return "", joinCause(ctx, err)
	}
	if !schema.Valid || schema.String == "" {
		return "public", nil
	}
	return schema.String, nil
}

func (r *Runner) pgTableExists(ctx context.Context, conn *sql.Conn, schema string) (bool, error) {
	var one int
	err := conn.QueryRowContext(ctx,
		"SELECT 1 FROM information_schema.tables WHERE table_schema = $1 AND table_name = $2 AND table_type = 'BASE TABLE'",
		schema, r.table).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, joinCause(ctx, err)
	}
	return true, nil
}

func (r *Runner) pgReadHistory(ctx context.Context, conn *sql.Conn, schema string) ([]StatusEntry, error) {
	full := r.pgFullTable(schema)
	rows, err := conn.QueryContext(ctx,
		"SELECT version, name, checksum, state, started_at, finished_at FROM "+full+" ORDER BY version") //nolint:gosec // G202: table identifier is quoted and validated.
	if err != nil {
		return nil, joinCause(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	entries := make([]StatusEntry, 0)
	for rows.Next() {
		var entry StatusEntry
		var state string
		var finished sql.NullTime
		if err := rows.Scan(&entry.Version, &entry.Name, &entry.Checksum, &state, &entry.StartedAt, &finished); err != nil {
			return nil, joinCause(ctx, err)
		}
		entry.State = State(state)
		if finished.Valid {
			entry.FinishedAt = finished.Time
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, joinCause(ctx, err)
	}
	return entries, nil
}

func (r *Runner) pgFullTable(schema string) string {
	return quoteIdent(schema) + "." + quoteIdent(r.table)
}

func (r *Runner) pgCreateTable(ctx context.Context, conn *sql.Conn, schema string) error {
	//nolint:gosec // G202: table identifier is quoted and validated.
	statement := "CREATE TABLE IF NOT EXISTS " + r.pgFullTable(schema) + ` (
		version BIGINT PRIMARY KEY,
		name TEXT NOT NULL,
		checksum TEXT NOT NULL,
		state TEXT NOT NULL CHECK (state IN ('applied', 'running')),
		started_at TIMESTAMPTZ NOT NULL,
		finished_at TIMESTAMPTZ
	)`
	if _, err := conn.ExecContext(ctx, statement); err != nil {
		return joinCause(ctx, err)
	}
	return nil
}

func (r *Runner) pgLockKey(schema string) int64 {
	sum := sha256.Sum256([]byte(schema + "\x00" + r.table))
	// #nosec G115 -- conversion of eight bytes to int64 is intentional and total.
	return int64(binary.BigEndian.Uint64(sum[:8]))
}

func (r *Runner) pgLock(ctx context.Context, conn *sql.Conn, schema string) error {
	key := r.pgLockKey(schema)
	deadline := time.Now().Add(r.lockTimeout)
	for {
		var acquired bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&acquired); err != nil {
			return joinCause(ctx, err)
		}
		if acquired {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w after %s", ErrLockTimeout, r.lockTimeout)
		}
		wait := 25 * time.Millisecond
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return contextError(ctx.Err(), context.Cause(ctx))
		case <-timer.C:
		}
	}
}

func discardConn(conn *sql.Conn) {
	if conn == nil {
		return
	}
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

func (r *Runner) applyPostgres(ctx context.Context, plan Plan, allowDestructive, allowOutOfOrder bool) (Report, error) {
	report := Report{Direction: plan.Direction}
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return report, joinCause(ctx, err)
	}
	defer discardConn(conn)
	schema, err := r.pgSchema(ctx, conn)
	if err != nil {
		return report, err
	}
	if lockErr := r.pgLock(ctx, conn, schema); lockErr != nil {
		return report, lockErr
	}
	exists, err := r.pgTableExists(ctx, conn, schema)
	if err != nil {
		return report, err
	}
	var history []StatusEntry
	if exists {
		history, err = r.pgReadHistory(ctx, conn, schema)
		if err != nil {
			return report, err
		}
	}
	expected, err := r.buildPlan(history, plan.target, allowOutOfOrder)
	if err != nil {
		return report, err
	}
	if plan.Direction == DirectionUp && len(expected.Steps) == 0 && len(plan.Steps) > 0 {
		return report, nil
	}
	if err := checkPlanMatches(plan, expected); err != nil {
		return report, err
	}
	if !allowDestructive {
		if err := checkDestructive(expected.Steps); err != nil {
			return report, err
		}
	}
	if !exists && len(expected.Steps) == 0 {
		return report, nil
	}
	if !exists {
		if err := r.pgCreateTable(ctx, conn, schema); err != nil {
			return report, err
		}
	}
	for index, step := range expected.Steps {
		if index > 0 {
			freshHistory, readErr := r.pgReadHistory(ctx, conn, schema)
			if readErr != nil {
				return report, readErr
			}
			remaining := Plan{Direction: plan.Direction, Steps: plan.Steps[index:]}
			fresh, planErr := r.buildPlan(freshHistory, targetForRemaining(plan, remaining.Steps), allowOutOfOrder)
			if planErr != nil {
				return report, planErr
			}
			if plan.Direction == DirectionUp && len(fresh.Steps) == 0 && len(remaining.Steps) > 0 {
				return report, nil
			}
			if matchErr := checkPlanMatches(remaining, fresh); matchErr != nil {
				return report, matchErr
			}
			if !allowDestructive {
				if confirmErr := checkDestructive(fresh.Steps); confirmErr != nil {
					return report, confirmErr
				}
			}
			step = fresh.Steps[0]
		}
		if err := r.pgExecuteStep(ctx, conn, schema, step); err != nil {
			// The connection is discarded when Apply returns, so a failed step
			// does not need a session reset and must not report a reset error.
			return report, err
		}
		report.Steps = append(report.Steps, CompletedStep{
			Version:   step.Version,
			Name:      step.Name,
			Direction: step.Direction,
			File:      step.File,
		})
		if resetErr := r.pgResetSession(ctx, conn); resetErr != nil {
			return report, stepError(step.Version, step.File, step.Direction,
				fmt.Errorf("session reset after completed step: %w", resetErr))
		}
	}
	return report, nil
}

func (r *Runner) pgExecuteStep(ctx context.Context, conn *sql.Conn, schema string, step Step) error {
	if step.NoTransaction {
		return r.pgRunNoTransactionStep(ctx, conn, schema, step)
	}
	return r.pgRunNormalStep(ctx, conn, schema, step)
}

func pgResetRole(ctx context.Context, query persistence.Querier) error {
	for _, statement := range []string{"RESET ROLE", "RESET SESSION AUTHORIZATION"} {
		if _, err := query.ExecContext(ctx, statement); err != nil {
			return joinCause(ctx, err)
		}
	}
	return nil
}

func (r *Runner) pgResetSession(ctx context.Context, conn *sql.Conn) error {
	resetCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := pgResetRole(resetCtx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(resetCtx, "RESET ALL"); err != nil {
		return joinCause(resetCtx, err)
	}
	return nil
}

func (r *Runner) pgRunNormalStep(ctx context.Context, conn *sql.Conn, schema string, step Step) error {
	full := r.pgFullTable(schema)
	runner, err := persistence.NewRunner(conn, r.dialect)
	if err != nil {
		return stepError(step.Version, step.File, step.Direction, err)
	}
	started := time.Now().UTC()
	persistCtx, stopPersistence := persistenceContext(ctx)
	defer stopPersistence()
	runErr := runner.Run(persistCtx, sql.TxOptions{}, func(callbackCtx context.Context, tx *persistence.Tx) error {
		var scriptErr error
		if err := tx.Savepoint(callbackCtx, func(spCtx context.Context, sp *persistence.Tx) error {
			_, execErr := sp.ExecContext(spCtx, step.sql)
			scriptErr = execErr
			return execErr
		}); err != nil {
			if savepointCleanupFailed(err, scriptErr) {
				return fmt.Errorf("normal step failed; part of the script may already be saved: %w", err)
			}
			return fmt.Errorf("normal step failed; the step was undone: %w", err)
		}
		if resetErr := pgResetRole(callbackCtx, tx); resetErr != nil {
			return resetErr
		}
		finished := time.Now().UTC()
		switch step.Direction {
		case DirectionUp:
			_, err := tx.ExecContext(callbackCtx,
				"INSERT INTO "+full+" (version, name, checksum, state, started_at, finished_at) VALUES ($1, $2, $3, $4, $5, $6)",
				step.Version, step.Name, step.Checksum, string(StateApplied), started, finished)
			return err
		case DirectionDown:
			_, err := tx.ExecContext(callbackCtx, "DELETE FROM "+full+" WHERE version = $1", step.Version)
			return err
		default:
			return fmt.Errorf("migration: unknown direction %q", step.Direction)
		}
	})
	if runErr != nil {
		if errors.Is(runErr, persistence.ErrCommit) {
			runErr = fmt.Errorf("commit outcome unknown; do not retry: %w", runErr)
		}
		return stepError(step.Version, step.File, step.Direction, joinCause(ctx, runErr))
	}
	return nil
}

func (r *Runner) pgRunNoTransactionStep(ctx context.Context, conn *sql.Conn, schema string, step Step) error {
	full := r.pgFullTable(schema)
	started := time.Now().UTC()
	switch step.Direction {
	case DirectionUp:
		_, err := conn.ExecContext(ctx,
			"INSERT INTO "+full+" (version, name, checksum, state, started_at, finished_at) VALUES ($1, $2, $3, $4, $5, NULL)", //nolint:gosec // G202: table identifier is quoted and validated.
			step.Version, step.Name, step.Checksum, string(StateRunning), started)
		if err != nil {
			return stepError(step.Version, step.File, step.Direction, joinCause(ctx, err))
		}
	case DirectionDown:
		result, err := conn.ExecContext(ctx,
			"UPDATE "+full+" SET state = $1, started_at = $2, finished_at = NULL WHERE version = $3 AND state = $4", //nolint:gosec // G202: table identifier is quoted and validated.
			string(StateRunning), started, step.Version, string(StateApplied))
		if err != nil {
			return stepError(step.Version, step.File, step.Direction, joinCause(ctx, err))
		}
		if affected, affectedErr := result.RowsAffected(); affectedErr == nil && affected == 0 {
			return stepError(step.Version, step.File, step.Direction, ErrNotRunning)
		}
	default:
		return stepError(step.Version, step.File, step.Direction, fmt.Errorf("migration: unknown direction %q", step.Direction))
	}
	if _, err := conn.ExecContext(ctx, step.sql); err != nil {
		return stepError(step.Version, step.File, step.Direction,
			fmt.Errorf("no-transaction step failed; the running row is left for Resolve: %w", joinCause(ctx, err)))
	}
	if resetErr := r.pgResetSession(ctx, conn); resetErr != nil {
		return stepError(step.Version, step.File, step.Direction,
			fmt.Errorf("session reset after no-transaction statement: %w", resetErr))
	}
	finished := time.Now().UTC()
	stateCtx, cancelState := stateContext(ctx)
	defer cancelState()
	switch step.Direction {
	case DirectionUp:
		result, err := conn.ExecContext(stateCtx,
			"UPDATE "+full+" SET state = $1, finished_at = $2 WHERE version = $3 AND state = $4", //nolint:gosec // G202: table identifier is quoted and validated.
			string(StateApplied), finished, step.Version, string(StateRunning))
		if err != nil {
			err = joinCause(stateCtx, err)
		}
		if stateErr := checkFinishedRows(step.Version, step.File, step.Direction, result, err); stateErr != nil {
			return stateErr
		}
	case DirectionDown:
		result, err := conn.ExecContext(stateCtx,
			"DELETE FROM "+full+" WHERE version = $1 AND state = $2", //nolint:gosec // G202: table identifier is quoted and validated.
			step.Version, string(StateRunning))
		if err != nil {
			err = joinCause(stateCtx, err)
		}
		if stateErr := checkFinishedRows(step.Version, step.File, step.Direction, result, err); stateErr != nil {
			return stateErr
		}
	}
	return nil
}

func (r *Runner) resolvePostgres(ctx context.Context, version int64, resolution Resolution, file string) error {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return joinCause(ctx, err)
	}
	defer discardConn(conn)
	schema, err := r.pgSchema(ctx, conn)
	if err != nil {
		return err
	}
	if lockErr := r.pgLock(ctx, conn, schema); lockErr != nil {
		return lockErr
	}
	exists, err := r.pgTableExists(ctx, conn, schema)
	if err != nil {
		return err
	}
	if !exists {
		return stepError(version, file, DirectionUp, ErrNotRunning)
	}
	history, err := r.pgReadHistory(ctx, conn, schema)
	if err != nil {
		return err
	}
	found := false
	for _, entry := range history {
		if entry.Version == version {
			found = entry.State == StateRunning
			break
		}
	}
	if !found {
		return stepError(version, file, DirectionUp, ErrNotRunning)
	}
	full := r.pgFullTable(schema)
	switch resolution {
	case MarkApplied:
		finished := time.Now().UTC()
		if _, err := conn.ExecContext(ctx,
			"UPDATE "+full+" SET state = $1, finished_at = $2 WHERE version = $3", //nolint:gosec // G202: table identifier is quoted and validated.
			string(StateApplied), finished, version); err != nil {
			return stepError(version, file, DirectionUp, joinCause(ctx, err))
		}
	case MarkNotApplied:
		if _, err := conn.ExecContext(ctx, "DELETE FROM "+full+" WHERE version = $1", version); err != nil { //nolint:gosec // G202: table identifier is quoted and validated.
			return stepError(version, file, DirectionUp, joinCause(ctx, err))
		}
	}
	return nil
}
