// Package controlplane provides durable resource state and keyed reconciliation.
package controlplane

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Kind identifies a resource table.
type Kind string

const (
	Lane     Kind = "lanes"
	WorkItem Kind = "work_items"
	Attempt  Kind = "attempts"
	Review   Kind = "reviews"
	Release  Kind = "releases"
	Decision Kind = "decisions"
	Approval Kind = "approvals"
	Runner   Kind = "runners"
	Budget   Kind = "budgets"
)

var tables = [...]Kind{Lane, WorkItem, Attempt, Review, Release, Decision, Approval, Runner, Budget}

func (k Kind) valid() bool {
	for _, table := range tables {
		if k == table {
			return true
		}
	}
	return false
}

// Key identifies a resource within its kind.
type Key struct {
	Kind Kind
	ID   string
}

func (k Key) valid() bool { return k.Kind.valid() && k.ID != "" }

// Resource is the local snapshot of a resource. Revision zero denotes absence.
type Resource struct {
	Revision int64
	Phase    string
	Data     json.RawMessage
}

// Change replaces a snapshot at ExpectedRevision. Step, when set, identifies
// the logical step within the resource, including any inputs that distinguish
// successive runs of that step.
type Change struct {
	ExpectedRevision int64
	Phase            string
	Data             json.RawMessage
	Cause            string
	Step             string
}

// ErrConflict means the caller must read the current snapshot and decide again.
var ErrConflict = errors.New("resource revision changed")

// Store holds resource snapshots, step checkpoints and phase history.
type Store struct {
	db *sql.DB

	mu          sync.Mutex
	controllers map[*Controller]struct{}
}

// Open opens or creates a file-backed store. The control plane owns one Store
// per database.
func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("missing store path")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	// Serialize local transactions so their read-to-write upgrades cannot race.
	db.SetMaxOpenConns(1)
	if err := initialize(ctx, db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize control plane store: %w", err)
	}
	return &Store{db: db, controllers: make(map[*Controller]struct{})}, nil
}

func initialize(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return fmt.Errorf("expected WAL journal mode, got %q", mode)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Opening an existing store keeps its rows and only creates missing tables.
	for _, table := range tables {
		if _, err := tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+string(table)+` (
			id TEXT PRIMARY KEY NOT NULL,
			revision INTEGER NOT NULL,
			phase TEXT NOT NULL,
			data BLOB
		)`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS steps (
			kind TEXT NOT NULL,
			resource_id TEXT NOT NULL,
			step TEXT NOT NULL,
			PRIMARY KEY (kind, resource_id, step)
		);
		CREATE TABLE IF NOT EXISTS events (
			sequence INTEGER PRIMARY KEY,
			kind TEXT NOT NULL,
			resource_id TEXT NOT NULL,
			from_phase TEXT NOT NULL,
			to_phase TEXT NOT NULL,
			cause TEXT NOT NULL,
			recorded_at INTEGER NOT NULL
		);
		CREATE INDEX IF NOT EXISTS events_by_resource ON events(kind, resource_id, sequence);
	`); err != nil {
		return err
	}
	return tx.Commit()
}

// Close releases the database after its controllers have stopped.
func (s *Store) Close() error { return s.db.Close() }

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readResource(ctx context.Context, q rowQuerier, key Key) (Resource, error) {
	var resource Resource
	var data []byte
	err := q.QueryRowContext(ctx, "SELECT revision, phase, data FROM "+string(key.Kind)+" WHERE id = ?", key.ID).
		Scan(&resource.Revision, &resource.Phase, &data)
	resource.Data = data
	if errors.Is(err, sql.ErrNoRows) {
		return Resource{}, nil
	}
	return resource, err
}

// Get loads a snapshot, returning a zero revision for a key that is absent.
func (s *Store) Get(ctx context.Context, key Key) (Resource, error) {
	if !key.valid() {
		return Resource{}, fmt.Errorf("invalid resource key %v", key)
	}
	return readResource(ctx, s.db, key)
}

func stepRecorded(ctx context.Context, q rowQuerier, key Key, step string) (bool, error) {
	var recorded bool
	err := q.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM steps WHERE kind = ? AND resource_id = ? AND step = ?)
	`, key.Kind, key.ID, step).Scan(&recorded)
	return recorded, err
}

// StepRecorded reports whether the step's result has already been committed.
// A controller performing an external action must also identify an earlier
// effect at its destination if the process stopped before recording the step.
func (s *Store) StepRecorded(ctx context.Context, key Key, step string) (bool, error) {
	if !key.valid() || step == "" {
		return false, fmt.Errorf("invalid step %q for resource key %v", step, key)
	}
	return stepRecorded(ctx, s.db, key, step)
}

// Write commits the snapshot, its phase event and its step checkpoint together.
// An already recorded step or an unchanged snapshot without a new step is a no-op.
func (s *Store) Write(ctx context.Context, key Key, change Change) (bool, error) {
	if !key.valid() {
		return false, fmt.Errorf("invalid resource key %v", key)
	}
	if len(change.Data) != 0 && !json.Valid(change.Data) {
		return false, errors.New("resource data must be JSON")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	if change.Step != "" {
		recorded, err := stepRecorded(ctx, tx, key, change.Step)
		if err != nil || recorded {
			return false, err
		}
	}
	current, err := readResource(ctx, tx, key)
	if err != nil {
		return false, err
	}
	if current.Revision != change.ExpectedRevision {
		return false, ErrConflict
	}
	phaseChanged := current.Phase != change.Phase
	if current.Revision != 0 && !phaseChanged && bytes.Equal(current.Data, change.Data) && change.Step == "" {
		return false, nil
	}
	if phaseChanged && change.Cause == "" {
		return false, errors.New("phase change requires a cause")
	}

	// The revision fences stale snapshots, and a committed step key fences
	// retries even after a later write has advanced the revision.
	if _, err := tx.ExecContext(ctx, "INSERT INTO "+string(key.Kind)+` (id, revision, phase, data) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET revision = excluded.revision, phase = excluded.phase, data = excluded.data
	`, key.ID, current.Revision+1, change.Phase, []byte(change.Data)); err != nil {
		return false, err
	}
	if change.Step != "" {
		if _, err := tx.ExecContext(ctx, "INSERT INTO steps (kind, resource_id, step) VALUES (?, ?, ?)",
			key.Kind, key.ID, change.Step); err != nil {
			return false, err
		}
	}
	if phaseChanged {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO events (kind, resource_id, from_phase, to_phase, cause, recorded_at) VALUES (?, ?, ?, ?, ?, ?)
		`, key.Kind, key.ID, current.Phase, change.Phase, change.Cause, time.Now().UnixNano()); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}

	// Publish only committed changes. The startup scan recovers a notification
	// lost between commit and enqueue.
	s.mu.Lock()
	defer s.mu.Unlock()
	for controller := range s.controllers {
		controller.Enqueue(key)
	}
	return true, nil
}

func (s *Store) keys(ctx context.Context, kind Kind) ([]Key, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM "+string(kind))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var keys []Key
	for rows.Next() {
		key := Key{Kind: kind}
		if err := rows.Scan(&key.ID); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
