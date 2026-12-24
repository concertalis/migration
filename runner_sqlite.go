package migration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/concertalis/persistence"
)

func (r *Runner) sqliteReadHistoryReadOnly(ctx context.Context) ([]StatusEntry, error) {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return nil, joinCause(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	exists, err := r.sqliteTableExists(ctx, conn)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	return r.sqliteReadHistory(ctx, conn)
}

func (r *Runner) sqliteTableExists(ctx context.Context, query persistence.Querier) (bool, error) {
	var one int
	err := query.QueryRowContext(ctx,
		"SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?", r.table).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, joinCause(ctx, err)
	}
	return true, nil
}

func (r *Runner) sqliteReadHistory(ctx context.Context, query persistence.Querier) ([]StatusEntry, error) {
	rows, err := query.QueryContext(ctx,
		"SELECT version, name, checksum, state, started_at, finished_at FROM "+quoteIdent(r.table)+" ORDER BY version")
	if err != nil {
		return nil, joinCause(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	entries := make([]StatusEntry, 0)
	for rows.Next() {
		var entry StatusEntry
		var state string
		var started string
		var finished sql.NullString
		if err := rows.Scan(&entry.Version, &entry.Name, &entry.Checksum, &state, &started, &finished); err != nil {
			return nil, joinCause(ctx, err)
		}
		entry.State = State(state)
		parsedStart, parseErr := time.Parse(time.RFC3339Nano, started)
		if parseErr != nil {
			return nil, fmt.Errorf("migration: parse started_at for version %d: %w", entry.Version, parseErr)
		}
		entry.StartedAt = parsedStart
		if finished.Valid {
			parsedFinish, finishErr := time.Parse(time.RFC3339Nano, finished.String)
			if finishErr != nil {
				return nil, fmt.Errorf("migration: parse finished_at for version %d: %w", entry.Version, finishErr)
			}
			entry.FinishedAt = parsedFinish
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, joinCause(ctx, err)
	}
	return entries, nil
}

func (r *Runner) sqliteCreateTable(ctx context.Context, query persistence.Querier) error {
	statement := "CREATE TABLE IF NOT EXISTS " + quoteIdent(r.table) + ` (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		checksum TEXT NOT NULL,
		state TEXT NOT NULL CHECK (state IN ('applied', 'running')),
		started_at TEXT NOT NULL,
		finished_at TEXT
	)`
	if _, err := query.ExecContext(ctx, statement); err != nil {
		return joinCause(ctx, err)
	}
	return nil
}

func (r *Runner) sqliteTouch(ctx context.Context, query persistence.Querier) error {
	// A write statement first guarantees a write transaction. Versions are
	// positive, so this changes no row.
	if _, err := query.ExecContext(ctx, "DELETE FROM "+quoteIdent(r.table)+" WHERE version < 0"); err != nil {
		return joinCause(ctx, err)
	}
	return nil
}

func sqlitePragmaInt(ctx context.Context, query persistence.Querier, name string) (int, error) {
	var value int
	if err := query.QueryRowContext(ctx, "PRAGMA "+name).Scan(&value); err != nil {
		return 0, joinCause(ctx, err)
	}
	return value, nil
}

func sqliteSetPragmaInt(ctx context.Context, query persistence.Querier, name string, value int) error {
	if _, err := query.ExecContext(ctx, fmt.Sprintf("PRAGMA %s = %d", name, value)); err != nil {
		return joinCause(ctx, err)
	}
	return nil
}

func restoreSQLitePragma(ctx context.Context, conn *sql.Conn, name string, value int) error {
	resetCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := conn.ExecContext(resetCtx, fmt.Sprintf("PRAGMA %s = %d", name, value)); err != nil {
		return joinCause(resetCtx, err)
	}
	return nil
}

func (r *Runner) sqliteRunWithRetry(
	ctx context.Context,
	conn *sql.Conn,
	deadline time.Time,
	started *bool,
	fn func(context.Context, *persistence.Tx) error,
) error {
	runner, err := persistence.NewRunner(conn, r.dialect)
	if err != nil {
		return err
	}
	persistCtx, stopPersistence := persistenceContext(ctx)
	defer stopPersistence()
	for {
		if err := ctx.Err(); err != nil {
			return contextError(err, context.Cause(ctx))
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("%w after %s", ErrLockTimeout, r.lockTimeout)
		}
		waitMs := max(min(remaining.Milliseconds(), 250), 1)
		if err := sqliteSetPragmaInt(ctx, conn, "busy_timeout", int(waitMs)); err != nil {
			if ctx.Err() != nil {
				return contextError(ctx.Err(), context.Cause(ctx))
			}
			return err
		}
		runErr := runner.Run(persistCtx, sql.TxOptions{}, fn)
		if runErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return contextError(runErr, ctx.Err(), context.Cause(ctx))
		}
		if started != nil && *started {
			return runErr
		}
		if !r.dialect.IsConflict(runErr) {
			return runErr
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w after %s", ErrLockTimeout, r.lockTimeout)
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return contextError(ctx.Err(), context.Cause(ctx))
		case <-timer.C:
		}
	}
}

func (r *Runner) applySQLite(ctx context.Context, plan Plan, allowDestructive, allowOutOfOrder bool) (Report, error) {
	report := Report{Direction: plan.Direction}
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return report, joinCause(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	originalBusy, err := sqlitePragmaInt(ctx, conn, "busy_timeout")
	if err != nil {
		return report, err
	}
	defer func() { _ = restoreSQLitePragma(ctx, conn, "busy_timeout", originalBusy) }()

	if len(plan.Steps) == 0 {
		exists, existsErr := r.sqliteTableExists(ctx, conn)
		if existsErr != nil {
			return report, existsErr
		}
		var history []StatusEntry
		if exists {
			var readErr error
			history, readErr = r.sqliteReadHistory(ctx, conn)
			if readErr != nil {
				return report, readErr
			}
		}
		expected, buildErr := r.buildPlan(history, plan.target, allowOutOfOrder)
		if buildErr != nil {
			return report, buildErr
		}
		if matchErr := checkPlanMatches(plan, expected); matchErr != nil {
			return report, matchErr
		}
		if !allowDestructive {
			if confirmErr := checkDestructive(expected.Steps); confirmErr != nil {
				return report, confirmErr
			}
		}
		return report, nil
	}
	for index := range plan.Steps {
		step, stepErr := r.sqliteExecuteStep(ctx, conn, plan, index, allowDestructive, allowOutOfOrder, originalBusy)
		if stepErr != nil {
			if errors.Is(stepErr, errPlanSatisfied) {
				return report, nil
			}
			if step.Version != 0 {
				report.Steps = append(report.Steps, CompletedStep{
					Version:   step.Version,
					Name:      step.Name,
					Direction: step.Direction,
					File:      step.File,
				})
			}
			return report, stepErr
		}
		report.Steps = append(report.Steps, CompletedStep{
			Version:   step.Version,
			Name:      step.Name,
			Direction: step.Direction,
			File:      step.File,
		})
	}
	return report, nil
}

func (r *Runner) sqliteExecuteStep(
	ctx context.Context,
	conn *sql.Conn,
	plan Plan,
	index int,
	allowDestructive bool,
	allowOutOfOrder bool,
	originalBusy int,
) (result Step, resultErr error) {
	planStep := plan.Steps[index]
	remaining := plan.Steps[index:]
	deadline := time.Now().Add(r.lockTimeout)

	if planStep.ForeignKeysOff {
		if planStep.NoTransaction {
			return Step{}, stepError(planStep.Version, planStep.File, planStep.Direction,
				errors.New("foreign-keys-off cannot be combined with no-transaction"))
		}
		originalFK, err := sqlitePragmaInt(ctx, conn, "foreign_keys")
		if err != nil {
			return Step{}, stepError(planStep.Version, planStep.File, planStep.Direction, err)
		}
		if err := sqliteSetPragmaInt(ctx, conn, "foreign_keys", 0); err != nil {
			return Step{}, stepError(planStep.Version, planStep.File, planStep.Direction, err)
		}
		defer func() {
			if restoreErr := restoreSQLitePragma(ctx, conn, "foreign_keys", originalFK); restoreErr != nil {
				discardConn(conn)
				wrapped := stepError(planStep.Version, planStep.File, planStep.Direction,
					fmt.Errorf("restore foreign_keys: %w", restoreErr))
				if resultErr == nil {
					// The step finished and its history row is saved; keep result so
					// the report still lists it as finished, as PostgreSQL does.
					resultErr = wrapped
				} else {
					resultErr = errors.Join(resultErr, wrapped)
				}
			}
		}()
	}

	if planStep.NoTransaction {
		return r.sqliteRunNoTransactionStep(ctx, conn, plan, remaining, deadline, originalBusy, allowDestructive, allowOutOfOrder)
	}

	started := false
	var current Step
	runErr := r.sqliteRunWithRetry(ctx, conn, deadline, &started, func(callbackCtx context.Context, tx *persistence.Tx) error {
		exists, existsErr := r.sqliteTableExists(callbackCtx, tx)
		if existsErr != nil {
			return existsErr
		}
		if exists {
			if touchErr := r.sqliteTouch(callbackCtx, tx); touchErr != nil {
				return touchErr
			}
		}
		var history []StatusEntry
		if exists {
			var readErr error
			history, readErr = r.sqliteReadHistory(callbackCtx, tx)
			if readErr != nil {
				return readErr
			}
		}
		expected, buildErr := r.buildPlan(history, targetForRemaining(plan, remaining), allowOutOfOrder)
		if buildErr != nil {
			return buildErr
		}
		if plan.Direction == DirectionUp && len(expected.Steps) == 0 && len(remaining) > 0 {
			return errPlanSatisfied
		}
		if matchErr := checkPlanMatches(Plan{Direction: plan.Direction, Steps: remaining}, expected); matchErr != nil {
			return matchErr
		}
		if !allowDestructive {
			if confirmErr := checkDestructive(expected.Steps); confirmErr != nil {
				return confirmErr
			}
		}
		current = expected.Steps[0]
		if !exists {
			if createErr := r.sqliteCreateTable(callbackCtx, tx); createErr != nil {
				return createErr
			}
		}
		var baseline fkViolationCounts
		if current.ForeignKeysOff {
			var fkErr error
			baseline, fkErr = sqliteForeignKeyViolations(callbackCtx, tx)
			if fkErr != nil {
				return fkErr
			}
		}
		startedAt := time.Now().UTC()
		var scriptErr error
		if saveErr := tx.Savepoint(callbackCtx, func(spCtx context.Context, sp *persistence.Tx) error {
			started = true
			_, execErr := sp.ExecContext(spCtx, current.sql)
			scriptErr = execErr
			return execErr
		}); saveErr != nil {
			if savepointCleanupFailed(saveErr, scriptErr) {
				return fmt.Errorf("normal step failed; part of the script may already be saved: %w", saveErr)
			}
			return fmt.Errorf("normal step failed; the step was undone: %w", saveErr)
		}
		if current.ForeignKeysOff {
			after, checkErr := sqliteForeignKeyViolations(callbackCtx, tx)
			if checkErr != nil {
				return checkErr
			}
			if key, isNew := after.newViolation(baseline); isNew {
				return fmt.Errorf("foreign-key check found a new broken reference (%s); the step was rolled back", key)
			}
		}
		finished := time.Now().UTC()
		switch current.Direction {
		case DirectionUp:
			_, insertErr := tx.ExecContext(callbackCtx,
				"INSERT INTO "+quoteIdent(r.table)+" (version, name, checksum, state, started_at, finished_at) VALUES (?, ?, ?, ?, ?, ?)",
				current.Version, current.Name, current.Checksum, string(StateApplied), sqliteTimeFormat(startedAt), sqliteTimeFormat(finished))
			return insertErr
		case DirectionDown:
			_, deleteErr := tx.ExecContext(callbackCtx, "DELETE FROM "+quoteIdent(r.table)+" WHERE version = ?", current.Version)
			return deleteErr
		default:
			return fmt.Errorf("migration: unknown direction %q", current.Direction)
		}
	})
	if runErr != nil {
		if errors.Is(runErr, errPlanSatisfied) {
			return Step{}, errPlanSatisfied
		}
		if _, ok := errors.AsType[*StepError](runErr); ok {
			return Step{}, runErr
		}
		if errors.Is(runErr, persistence.ErrCommit) {
			runErr = fmt.Errorf("commit outcome unknown; do not retry: %w", runErr)
		}
		return Step{}, stepError(planStep.Version, planStep.File, planStep.Direction, joinCause(ctx, runErr))
	}
	return current, nil
}

func (r *Runner) sqliteRunNoTransactionStep(
	ctx context.Context,
	conn *sql.Conn,
	plan Plan,
	remaining []Step,
	deadline time.Time,
	originalBusy int,
	allowDestructive bool,
	allowOutOfOrder bool,
) (Step, error) {
	planStep := remaining[0]
	var current Step
	runErr := r.sqliteRunWithRetry(ctx, conn, deadline, nil, func(callbackCtx context.Context, tx *persistence.Tx) error {
		exists, existsErr := r.sqliteTableExists(callbackCtx, tx)
		if existsErr != nil {
			return existsErr
		}
		if exists {
			if touchErr := r.sqliteTouch(callbackCtx, tx); touchErr != nil {
				return touchErr
			}
		}
		var history []StatusEntry
		if exists {
			var readErr error
			history, readErr = r.sqliteReadHistory(callbackCtx, tx)
			if readErr != nil {
				return readErr
			}
		}
		expected, buildErr := r.buildPlan(history, targetForRemaining(plan, remaining), allowOutOfOrder)
		if buildErr != nil {
			return buildErr
		}
		if plan.Direction == DirectionUp && len(expected.Steps) == 0 && len(remaining) > 0 {
			return errPlanSatisfied
		}
		if matchErr := checkPlanMatches(Plan{Direction: plan.Direction, Steps: remaining}, expected); matchErr != nil {
			return matchErr
		}
		if !allowDestructive {
			if confirmErr := checkDestructive(expected.Steps); confirmErr != nil {
				return confirmErr
			}
		}
		current = expected.Steps[0]
		if !exists {
			if createErr := r.sqliteCreateTable(callbackCtx, tx); createErr != nil {
				return createErr
			}
		}
		started := time.Now().UTC()
		switch current.Direction {
		case DirectionUp:
			_, insertErr := tx.ExecContext(callbackCtx,
				"INSERT INTO "+quoteIdent(r.table)+" (version, name, checksum, state, started_at, finished_at) VALUES (?, ?, ?, ?, ?, NULL)",
				current.Version, current.Name, current.Checksum, string(StateRunning), sqliteTimeFormat(started))
			return insertErr
		case DirectionDown:
			result, execErr := tx.ExecContext(callbackCtx,
				"UPDATE "+quoteIdent(r.table)+" SET state = ?, started_at = ?, finished_at = NULL WHERE version = ? AND state = ?",
				string(StateRunning), sqliteTimeFormat(started), current.Version, string(StateApplied))
			if execErr != nil {
				return execErr
			}
			if affected, affectedErr := result.RowsAffected(); affectedErr == nil && affected == 0 {
				return stepError(current.Version, current.File, current.Direction, ErrNotRunning)
			}
			return nil
		default:
			return fmt.Errorf("migration: unknown direction %q", current.Direction)
		}
	})
	if runErr != nil {
		if _, ok := errors.AsType[*StepError](runErr); ok {
			return Step{}, runErr
		}
		if errors.Is(runErr, persistence.ErrCommit) {
			runErr = fmt.Errorf("commit outcome unknown; do not retry: %w", runErr)
		}
		return Step{}, stepError(planStep.Version, planStep.File, planStep.Direction, joinCause(ctx, runErr))
	}
	if err := sqliteSetPragmaInt(ctx, conn, "busy_timeout", originalBusy); err != nil {
		return Step{}, stepError(current.Version, current.File, current.Direction,
			fmt.Errorf("no-transaction step failed before the script; the running row is left for Resolve: %w", err))
	}
	if _, err := conn.ExecContext(ctx, current.sql); err != nil {
		return Step{}, stepError(current.Version, current.File, current.Direction,
			fmt.Errorf("no-transaction step failed; the running row is left for Resolve: %w", joinCause(ctx, err)))
	}
	finished := time.Now().UTC()
	stateCtx, cancelState := stateContext(ctx)
	defer cancelState()
	switch current.Direction {
	case DirectionUp:
		result, err := conn.ExecContext(stateCtx,
			"UPDATE "+quoteIdent(r.table)+" SET state = ?, finished_at = ? WHERE version = ? AND state = ?", //nolint:gosec // G202: table identifier is quoted and validated.
			string(StateApplied), sqliteTimeFormat(finished), current.Version, string(StateRunning))
		if err != nil {
			err = joinCause(stateCtx, err)
		}
		if stateErr := checkFinishedRows(current.Version, current.File, current.Direction, result, err); stateErr != nil {
			return Step{}, stateErr
		}
	case DirectionDown:
		result, err := conn.ExecContext(stateCtx,
			"DELETE FROM "+quoteIdent(r.table)+" WHERE version = ? AND state = ?", //nolint:gosec // G202: table identifier is quoted and validated.
			current.Version, string(StateRunning))
		if err != nil {
			err = joinCause(stateCtx, err)
		}
		if stateErr := checkFinishedRows(current.Version, current.File, current.Direction, result, err); stateErr != nil {
			return Step{}, stateErr
		}
	}
	return current, nil
}

func (r *Runner) resolveSQLite(ctx context.Context, version int64, resolution Resolution, file string) error {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return joinCause(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	originalBusy, err := sqlitePragmaInt(ctx, conn, "busy_timeout")
	if err != nil {
		return err
	}
	defer func() { _ = restoreSQLitePragma(ctx, conn, "busy_timeout", originalBusy) }()
	deadline := time.Now().Add(r.lockTimeout)
	runErr := r.sqliteRunWithRetry(ctx, conn, deadline, nil, func(callbackCtx context.Context, tx *persistence.Tx) error {
		exists, existsErr := r.sqliteTableExists(callbackCtx, tx)
		if existsErr != nil {
			return existsErr
		}
		if !exists {
			return stepError(version, file, DirectionUp, ErrNotRunning)
		}
		if touchErr := r.sqliteTouch(callbackCtx, tx); touchErr != nil {
			return touchErr
		}
		history, readErr := r.sqliteReadHistory(callbackCtx, tx)
		if readErr != nil {
			return readErr
		}
		running := false
		for _, entry := range history {
			if entry.Version == version {
				running = entry.State == StateRunning
				break
			}
		}
		if !running {
			return stepError(version, file, DirectionUp, ErrNotRunning)
		}
		switch resolution {
		case MarkApplied:
			finished := time.Now().UTC()
			_, execErr := tx.ExecContext(callbackCtx,
				"UPDATE "+quoteIdent(r.table)+" SET state = ?, finished_at = ? WHERE version = ?",
				string(StateApplied), sqliteTimeFormat(finished), version)
			return execErr
		case MarkNotApplied:
			_, execErr := tx.ExecContext(callbackCtx,
				"DELETE FROM "+quoteIdent(r.table)+" WHERE version = ?", version)
			return execErr
		default:
			return fmt.Errorf("migration: unknown resolution %q", resolution)
		}
	})
	if runErr != nil {
		if _, ok := errors.AsType[*StepError](runErr); ok {
			return runErr
		}
		return stepError(version, file, DirectionUp, joinCause(ctx, runErr))
	}
	return nil
}

type fkViolationCounts map[string]int

func sqliteForeignKeyViolations(ctx context.Context, query persistence.Querier) (fkViolationCounts, error) {
	rows, err := query.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return nil, joinCause(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	out := make(fkViolationCounts)
	for rows.Next() {
		var table string
		var rowid sql.NullInt64
		var parent string
		var fkid int64
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return nil, joinCause(ctx, err)
		}
		rowidText := "null"
		if rowid.Valid {
			rowidText = strconv.FormatInt(rowid.Int64, 10)
		}
		key := fmt.Sprintf("%s|%s|%s|%d", table, rowidText, parent, fkid)
		out[key]++
	}
	if err := rows.Err(); err != nil {
		return nil, joinCause(ctx, err)
	}
	return out, nil
}

func (f fkViolationCounts) newViolation(before fkViolationCounts) (string, bool) {
	for key, count := range f {
		if count > before[key] {
			return key, true
		}
	}
	return "", false
}
