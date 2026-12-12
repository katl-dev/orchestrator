package runner

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"
)

type phase string

const (
	waiting phase = "waiting"
	started phase = "started"
	ended   phase = "ended"
)

// roundFilesTable is the outbox of a round's files. A row stays until the
// control plane holds its round, so a restart still delivers it. It is a table
// of its own because an existing runner.db is not migrated.
const roundFilesTable = `CREATE TABLE IF NOT EXISTS round_files (
	attempt_id TEXT NOT NULL,
	round INTEGER NOT NULL CHECK (round >= 1),
	name TEXT NOT NULL,
	data BLOB NOT NULL,
	PRIMARY KEY (attempt_id, round, name)
)`

// workItemsTable records each work item the runner holds a directory for, so the
// disk reconcile pass can tell a released item from an open one. It is a table of
// its own because an existing runner.db is not migrated.
const workItemsTable = `CREATE TABLE IF NOT EXISTS work_items (
	work_item TEXT PRIMARY KEY NOT NULL,
	released INTEGER NOT NULL
)`

func openState(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"}
	// Deliberate duplication: controlplane/store.go opens its own SQLite database.
	// Share the open only if the runner needs that store's checks.
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS attempts (
		id TEXT PRIMARY KEY NOT NULL,
		lease BLOB NOT NULL,
		phase TEXT NOT NULL CHECK (phase IN ('waiting', 'started', 'ended')),
		stop_requested INTEGER NOT NULL,
		result BLOB,
		events_total INTEGER NOT NULL,
		events_acked INTEGER NOT NULL,
		log_total INTEGER NOT NULL,
		log_acked INTEGER NOT NULL,
		usage_latest BLOB,
		usage_held INTEGER NOT NULL
	)`)
	if err == nil {
		_, err = db.Exec(roundFilesTable)
	}
	if err == nil {
		_, err = db.Exec(environmentsSchema)
	}
	if err == nil {
		_, err = db.Exec(workItemsTable)
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func (r *Runner) loadAttempts() error {
	rows, err := r.db.Query("SELECT id, lease, phase, stop_requested, result, events_total, events_acked, log_total, log_acked, usage_latest, usage_held FROM attempts ORDER BY id")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var lease, result, usage []byte
		a := &attempt{lease: &apiv1.Lease{}}
		if err := rows.Scan(&id, &lease, &a.phase, &a.stopRequested, &result,
			&a.eventsTotal, &a.eventsAcked, &a.logTotal, &a.logAcked, &usage, &a.usageHeld); err != nil {
			return err
		}
		if err := proto.Unmarshal(lease, a.lease); err != nil {
			return err
		}
		if a.lease.GetAttemptId() != id {
			return fmt.Errorf("attempt %q has a different lease identity", id)
		}
		if a.phase == ended {
			a.result = &apiv1.AttemptResult{}
			if err := proto.Unmarshal(result, a.result); err != nil {
				return err
			}
		}
		if len(usage) > 0 {
			a.usageLatest = &apiv1.UsageSnapshot{}
			if err := proto.Unmarshal(usage, a.usageLatest); err != nil {
				return err
			}
		}
		r.attempts[id] = a
		if a.phase == waiting {
			r.enqueue(a)
		}
	}
	return rows.Err()
}

// execer is the statement surface shared by *sql.DB and *sql.Tx.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// saveAttempt runs under mu. The lease ID identifies the row across every transition and retry.
func (r *Runner) saveAttempt(a *attempt) error {
	return saveAttemptTo(r.db, a)
}

func saveAttemptTo(ex execer, a *attempt) error {
	lease, err := proto.Marshal(a.lease)
	if err != nil {
		return err
	}
	result, err := proto.Marshal(a.result)
	if err != nil {
		return err
	}
	usage, err := proto.Marshal(a.usageLatest)
	if err != nil {
		return err
	}
	_, err = ex.Exec(`
		INSERT INTO attempts VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET phase=excluded.phase, stop_requested=excluded.stop_requested,
			result=excluded.result, events_total=excluded.events_total, events_acked=excluded.events_acked,
			log_total=excluded.log_total, log_acked=excluded.log_acked, usage_latest=excluded.usage_latest,
			usage_held=excluded.usage_held`,
		a.lease.GetAttemptId(), lease, a.phase, a.stopRequested, result,
		a.eventsTotal, a.eventsAcked, a.logTotal, a.logAcked, usage, a.usageHeld)
	if err != nil {
		return fmt.Errorf("save attempt %s: %w", a.lease.GetAttemptId(), err)
	}
	return nil
}

// recordRoundFiles keeps a round's files until the control plane holds them. A
// round already recorded keeps its first files, matching the control plane's
// repeat handling.
func (r *Runner) recordRoundFiles(id string, round int64, files map[string][]byte) error {
	if round < 1 || len(files) == 0 {
		return errors.New("round files require a positive round and at least one file")
	}
	// The control plane refuses these names, so a round holding one would
	// block every later upload. Refuse it here, before anything is kept.
	for name := range files {
		if !apitransport.ValidRoundFileName(name) {
			return fmt.Errorf("round file name %q is not a single path component", name)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.attempts[id] == nil {
		return fmt.Errorf("record round files: unknown attempt %q", id)
	}
	// A round that no call can carry would fail every pass and hold back the
	// attempts after this one. Refuse it here, before anything is kept, sized as
	// the request uploadRoundFiles sends.
	request := &apiv1.UploadRequest{
		AttemptId:  id,
		Generation: r.attempts[id].lease.GetGeneration(),
		Body:       &apiv1.UploadRequest_RoundFiles{RoundFiles: &apiv1.RoundFiles{Round: round, Files: files}},
	}
	if size := proto.Size(request); size > apitransport.MaxMessageSize {
		return fmt.Errorf("round %d files of attempt %s encode to %d bytes, over the %d byte upload limit", round, id, size, apitransport.MaxMessageSize)
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var held int
	if err := tx.QueryRow("SELECT count(*) FROM round_files WHERE attempt_id = ? AND round = ?", id, round).Scan(&held); err != nil {
		return err
	}
	if held > 0 {
		return nil
	}
	for name, data := range files {
		// An empty file can be a nil slice, which SQLite binds as NULL.
		if _, err := tx.Exec("INSERT INTO round_files VALUES (?, ?, ?, ?)", id, round, name, append([]byte{}, data...)); err != nil {
			return fmt.Errorf("record round files for attempt %s: %w", id, err)
		}
	}
	return tx.Commit()
}

// pendingRoundFiles reads the rounds not yet acknowledged, lowest first.
func (r *Runner) pendingRoundFiles(id string) ([]*apiv1.RoundFiles, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rows, err := r.db.Query("SELECT round, name, data FROM round_files WHERE attempt_id = ? ORDER BY round", id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var rounds []*apiv1.RoundFiles
	for rows.Next() {
		var round int64
		var name string
		var data []byte
		if err := rows.Scan(&round, &name, &data); err != nil {
			return nil, err
		}
		if len(rounds) == 0 || rounds[len(rounds)-1].GetRound() != round {
			rounds = append(rounds, &apiv1.RoundFiles{Round: round, Files: make(map[string][]byte)})
		}
		rounds[len(rounds)-1].Files[name] = data
	}
	return rounds, rows.Err()
}

// dropRoundFiles forgets the rounds up to and including one the control plane holds.
func (r *Runner) dropRoundFiles(id string, through int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.db.Exec("DELETE FROM round_files WHERE attempt_id = ? AND round <= ?", id, through)
	return err
}

// forgetAttempt deletes the attempt and its outbox in one commit, so a restart
// cannot leave rows that no attempt can load. Repeating it deletes nothing more.
func (r *Runner) forgetAttempt(id string) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, table := range []string{"DELETE FROM attempts WHERE id = ?", "DELETE FROM round_files WHERE attempt_id = ?"} {
		if _, err := tx.Exec(table, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// An environment is a function of its tree, so a row answers every reload of
// that tree until its profile disappears.
const environmentsSchema = `CREATE TABLE IF NOT EXISTS environments (
	tree TEXT PRIMARY KEY NOT NULL,
	shell TEXT NOT NULL,
	id TEXT NOT NULL,
	vars BLOB NOT NULL,
	closure BLOB NOT NULL
)`

// recordWorkItem writes the row of a work item a lease names. A repeat finds the
// row and only clears its released mark, so the lease that reopens an item
// outranks the mark.
func recordWorkItem(ex execer, item string) error {
	_, err := ex.Exec(`INSERT INTO work_items VALUES (?, 0) ON CONFLICT(work_item) DO UPDATE SET released = 0`, item)
	if err != nil {
		return fmt.Errorf("record work item %s: %w", item, err)
	}
	return nil
}

// markWorkItemReleased sets the mark on a recorded row. It never inserts, so an
// item the runner does not hold is ignored, and repeating it changes nothing.
func markWorkItemReleased(ex execer, item string) error {
	_, err := ex.Exec("UPDATE work_items SET released = 1 WHERE work_item = ?", item)
	if err != nil {
		return fmt.Errorf("release work item %s: %w", item, err)
	}
	return nil
}

// heldWorkItems lists every recorded work item, sorted. It runs under mu.
func (r *Runner) heldWorkItems() ([]string, error) {
	rows, err := r.db.Query("SELECT work_item FROM work_items ORDER BY work_item")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var items []string
	for rows.Next() {
		var item string
		if err := rows.Scan(&item); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// forgetWorkItem removes the row of a released item once the disk reconcile pass
// has removed its directory and cache. It deletes only a row that is still
// released, so a lease that arrived after the pass read the mark keeps its row.
// Repeating it deletes nothing more.
func (r *Runner) forgetWorkItem(item string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.db.Exec("DELETE FROM work_items WHERE work_item = ? AND released = 1", item)
	return err
}
