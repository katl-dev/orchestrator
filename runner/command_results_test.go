package runner

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

// Reject reusing a sequence number after all earlier uploads are acknowledged.
func TestCommandResultNumbersSurviveAcknowledgementAndRestart(t *testing.T) {
	cfg := Config{Root: t.TempDir()}
	r := testRunner(t, cfg)
	if err := r.recordCommandResult("attempt", "prepare", "first", unitState{}, false); err != nil {
		t.Fatal(err)
	}
	if err := r.dropCommandResults("attempt", 1); err != nil {
		t.Fatal(err)
	}
	restarted := testRunner(t, cfg)
	if err := restarted.recordCommandResult("attempt", "check-1", "second", unitState{TimedOut: true, ExitStatus: -1}, false); err != nil {
		t.Fatal(err)
	}
	results, err := restarted.pendingCommandResults("attempt")
	if err != nil || len(results) != 1 || results[0].GetNumber() != 2 ||
		results[0].GetOutcome() != "timed_out" || results[0].GetExitStatus() != -1 || results[0].GetMachineDigest() != "second" {
		t.Fatalf("pending commands = %v (error %v), want command 2 with timeout under the second digest", results, err)
	}
}

// Reject adding a column that CREATE TABLE IF NOT EXISTS cannot add to an existing outbox.
func TestCommandResultHostModeWithExistingOutbox(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`
		CREATE TABLE command_result_cursors (
			attempt_id TEXT PRIMARY KEY NOT NULL,
			number INTEGER NOT NULL CHECK (number >= 1)
		);
		CREATE TABLE command_results (
			attempt_id TEXT NOT NULL,
			number INTEGER NOT NULL CHECK (number >= 1),
			name TEXT NOT NULL,
			outcome TEXT NOT NULL,
			exit_status INTEGER NOT NULL,
			machine_digest TEXT NOT NULL,
			PRIMARY KEY (attempt_id, number)
		);
		INSERT INTO command_result_cursors VALUES ('attempt', 1);
		INSERT INTO command_results VALUES ('attempt', 1, 'prepare', 'passed', 0, 'first');
	`)
	if err := errors.Join(err, legacy.Close()); err != nil {
		t.Fatal(err)
	}

	db, err := openState(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	r := &Runner{db: db}
	if err := r.recordCommandResult("attempt", "host-check", "second", unitState{}, true); err != nil {
		t.Fatal(err)
	}
	results, err := r.pendingCommandResults("attempt")
	if err != nil || len(results) != 2 ||
		results[0].GetNumber() != 1 || results[0].GetName() != "prepare" || results[0].GetHost() ||
		results[1].GetNumber() != 2 || results[1].GetName() != "host-check" || !results[1].GetHost() {
		t.Fatalf("pending commands = %v (error %v), want sandboxed prepare then host-check on the host", results, err)
	}
}
