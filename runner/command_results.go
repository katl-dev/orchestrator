package runner

import (
	"fmt"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
)

const commandResultsSchema = `
	CREATE TABLE IF NOT EXISTS command_result_cursors (
		attempt_id TEXT PRIMARY KEY NOT NULL,
		number INTEGER NOT NULL CHECK (number >= 1)
	);
	CREATE TABLE IF NOT EXISTS command_results (
		attempt_id TEXT NOT NULL,
		number INTEGER NOT NULL CHECK (number >= 1),
		name TEXT NOT NULL,
		outcome TEXT NOT NULL,
		exit_status INTEGER NOT NULL,
		machine_digest TEXT NOT NULL,
		PRIMARY KEY (attempt_id, number)
	);
	-- A separate table keeps existing databases and older binaries' positional inserts usable.
	CREATE TABLE IF NOT EXISTS host_command_results (
		attempt_id TEXT NOT NULL,
		number INTEGER NOT NULL CHECK (number >= 1),
		PRIMARY KEY (attempt_id, number)
	);
`

func (r *Runner) recordCommandResult(id, name, digest string, state unitState, host bool) error {
	outcome := apitransport.CommandFailed
	switch {
	case state.TimedOut:
		outcome = apitransport.CommandTimedOut
	case state.ExitStatus == 0 && !state.Failed:
		outcome = apitransport.CommandPassed
	}

	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Keep the last assigned number after acknowledging the outbox. Updating
	// it with the result prevents gaps on restart and reuse of an uploaded key.
	var number int64
	err = tx.QueryRow(`INSERT INTO command_result_cursors VALUES (?, 1)
		ON CONFLICT (attempt_id) DO UPDATE SET number = number + 1 RETURNING number`, id).Scan(&number)
	if err != nil {
		return fmt.Errorf("number command result for attempt %s: %w", id, err)
	}
	// The attempt and number identify this execution on every upload retry.
	if _, err := tx.Exec("INSERT INTO command_results VALUES (?, ?, ?, ?, ?, ?)",
		id, number, name, outcome, state.ExitStatus, digest); err != nil {
		return fmt.Errorf("record command result for attempt %s: %w", id, err)
	}
	if host {
		if _, err := tx.Exec("INSERT INTO host_command_results VALUES (?, ?)", id, number); err != nil {
			return fmt.Errorf("record host command result for attempt %s: %w", id, err)
		}
	}
	return tx.Commit()
}

func (r *Runner) pendingCommandResults(id string) ([]*apiv1.CommandResult, error) {
	rows, err := r.db.Query(`SELECT result.number, result.name, result.outcome, result.exit_status, result.machine_digest,
		EXISTS (SELECT 1 FROM host_command_results AS host
			WHERE host.attempt_id = result.attempt_id AND host.number = result.number)
		FROM command_results AS result WHERE result.attempt_id = ? ORDER BY result.number`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var results []*apiv1.CommandResult
	for rows.Next() {
		result := &apiv1.CommandResult{}
		if err := rows.Scan(&result.Number, &result.Name, &result.Outcome, &result.ExitStatus, &result.MachineDigest, &result.Host); err != nil {
			return nil, err
		}
		results = append(results, result)
	}
	return results, rows.Err()
}

func (r *Runner) dropCommandResults(id string, through int64) error {
	// The acknowledged range detects repeats. Deleting it again leaves any
	// later execution in the outbox.
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, query := range []string{
		"DELETE FROM command_results WHERE attempt_id = ? AND number <= ?",
		"DELETE FROM host_command_results WHERE attempt_id = ? AND number <= ?",
	} {
		if _, err := tx.Exec(query, id, through); err != nil {
			return err
		}
	}
	return tx.Commit()
}
