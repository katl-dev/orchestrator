// Package controlplane provides durable resource state and keyed reconciliation.
package controlplane

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/katl-dev/orchestrator/target"
)

// Kind identifies a resource table.
type Kind string

const (
	Scope     Kind = "scope"
	WorkItem  Kind = "work_items"
	Merge     Kind = "merges"
	Attempt   Kind = "attempts"
	Review    Kind = "reviews"
	Release   Kind = "releases"
	Decision  Kind = "decisions"
	Approval  Kind = "approvals"
	Runner    Kind = "runners"
	Budget    Kind = "budgets"
	Filing    Kind = "filings"
	GateCheck Kind = "gate_checks"
)

var tables = [...]Kind{Scope, WorkItem, Merge, Attempt, Review, Release, Decision, Approval, Runner, Budget, Filing, GateCheck}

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

// ScopeKey identifies the repository-wide admission pass.
var ScopeKey = Key{Kind: Scope, ID: "scope"}

// ReleaseKey identifies the pass that opens a release. It has no stored row.
var ReleaseKey = Key{Kind: Release, ID: "open"}

// IssueKey identifies the WorkItem for the given issue number.
func IssueKey(n int) Key { return Key{Kind: WorkItem, ID: strconv.Itoa(n)} }

// WorkItemDone is the phase of a closed WorkItem.
const WorkItemDone = "done"

// WorkItemWaitMaintainer is the phase of a WorkItem waiting on a maintainer hold.
const WorkItemWaitMaintainer = "wait-maintainer"

func (k Key) valid() bool { return k.Kind.valid() && k.ID != "" }

// Resource is the local snapshot of a resource. Revision zero denotes absence.
type Resource struct {
	Revision int64
	Phase    string
	Data     json.RawMessage
}

// Change replaces a snapshot at ExpectedRevision. Step, when set, identifies
// the logical step within the resource, including any inputs that distinguish
// successive runs of that step. RecordEvent records the cause of a committed
// change even when the phase stays the same.
type Change struct {
	ExpectedRevision int64
	Phase            string
	Data             json.RawMessage
	Cause            string
	Step             string
	RecordEvent      bool
}

// ErrConflict means the caller must read the current snapshot and decide again.
var ErrConflict = errors.New("resource revision changed")

// Store errors distinguish file inspection failures from initialisation refusals.
var (
	ErrStoreMissing       = errors.New("store is missing")
	ErrStoreEmpty         = errors.New("store is empty")
	ErrStoreUnreadable    = errors.New("store is unreadable")
	ErrStoreUninitialised = errors.New("store is uninitialised")
	ErrStoreForeign       = errors.New("store names another repository")
	ErrStoreInUse         = errors.New("store is in use")
	ErrStoreHeld          = errors.New("store is held")
)

const replacedSuffix = ".replaced"

// Identity describes the store and its latest recorded activity at open.
type Identity struct {
	StoreID          string
	Repository       string
	CreatedAt        time.Time
	LatestRecordedAt time.Time
}

// InitResult reports the new store and the path of any store set aside.
type InitResult struct {
	Identity Identity
	SetAside string
}

// Store holds resource snapshots, step checkpoints and phase history.
type Store struct {
	db       *sql.DB
	identity Identity

	mu                   sync.Mutex
	subscribers          map[*subscriber]struct{}
	target               target.Config
	targetCommit         string
	rejectedConfigCommit string
	dependencies         map[int]DependencyFact
	dependencyPending    bool
	dependencyGeneration uint64
	workOrder            []Ranked
}

type subscriber struct {
	enqueue func(Key)
}

// Open opens an initialised store for the configured repository.
// Deliberate duplication: kindling/internal/control/store also checks SQLite integrity
// and opens in WAL mode. Joining is worthwhile if kindling adopts this store.
func Open(ctx context.Context, path, repository string) (*Store, error) {
	identity, err := inspect(ctx, path, repository)
	if err != nil {
		return nil, err
	}
	db, err := openDatabase(path, "rw")
	if err != nil {
		return nil, fmt.Errorf("%w: %q: %w", ErrStoreUnreadable, path, err)
	}
	if err := initialize(ctx, db, nil); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%w: initialise schema in %q: %w", ErrStoreUnreadable, path, err)
	}
	var latest sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT MAX(recorded_at) FROM events").Scan(&latest); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%w: read latest transaction in %q: %w", ErrStoreUnreadable, path, err)
	}
	identity.LatestRecordedAt = identity.CreatedAt
	if latest.Valid {
		identity.LatestRecordedAt = time.Unix(0, max(latest.Int64, identity.CreatedAt.UnixNano())).UTC()
	}
	return &Store{db: db, identity: identity, subscribers: make(map[*subscriber]struct{})}, nil
}

// Identity returns the store identity observed when the store was opened.
func (s *Store) Identity() Identity { return s.identity }

// RecordTarget records the validation outcome of a resync and keeps the last
// valid configuration in force.
func (s *Store) RecordTarget(data []byte, commit string) error {
	if commit == "" {
		return errors.New("target configuration commit is required")
	}
	cfg, err := target.Parse(data)
	s.mu.Lock()
	if err != nil {
		s.rejectedConfigCommit = commit
		s.mu.Unlock()
		return fmt.Errorf("parse target configuration at %q: %w", commit, err)
	}
	changed := s.targetCommit != commit
	s.target, s.targetCommit, s.rejectedConfigCommit = cfg, commit, ""
	s.mu.Unlock()
	if changed {
		s.notify(ScopeKey)
	}
	return nil
}

// Target returns a snapshot of the last valid configuration and its commit.
func (s *Store) Target() (target.Config, string, bool) {
	cfg, commit, _ := s.targetSnapshot()
	return cfg, commit, commit != ""
}

// targetSnapshot reads the active configuration and the rejection from the
// same resync state, so recovery can tell which settings apply to that head.
func (s *Store) targetSnapshot() (target.Config, string, string) {
	s.mu.Lock()
	cfg, commit, rejected := s.target, s.targetCommit, s.rejectedConfigCommit
	s.mu.Unlock()
	// RecordTarget replaces the snapshot wholesale, so it is safe to clone
	// the captured configuration after releasing the mutex.
	return cfg.Clone(), commit, rejected
}

// Init creates a store, optionally setting a held store aside first.
func Init(ctx context.Context, path, repository string, replace bool) (InitResult, error) {
	var result InitResult
	identity, err := inspect(ctx, path, repository)
	switch {
	case err == nil:
		return result, fmt.Errorf("%w: %q serves %s (store %s)", ErrStoreInUse, path, identity.Repository, identity.StoreID)
	case ctx.Err() != nil:
		return result, ctx.Err()
	case errors.Is(err, ErrStoreMissing), errors.Is(err, ErrStoreEmpty):
	case !replace:
		return result, fmt.Errorf("%w: %w (use --replace to set it aside)", ErrStoreHeld, err)
	default:
		result.SetAside = path + replacedSuffix
		if err := setAside(path, result.SetAside); err != nil {
			return InitResult{}, err
		}
	}

	// A retry after the record commits refuses the usable store above. If a
	// crash interrupts creation, the same missing, empty and held rules apply.
	id, err := randomID()
	if err != nil {
		return result, fmt.Errorf("generate store ID: %w", err)
	}
	now := time.Now().UTC()
	result.Identity = Identity{StoreID: id, Repository: repository, CreatedAt: now, LatestRecordedAt: now}
	db, err := openDatabase(path, "rwc")
	if err != nil {
		return result, err
	}
	err = errors.Join(initialize(ctx, db, &result.Identity), db.Close())
	if err != nil {
		return result, fmt.Errorf("initialise store %q: %w", path, err)
	}
	return result, nil
}

func randomID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

func setAside(path, aside string) error {
	suffixes := [...]string{"", "-wal", "-shm"}
	for _, suffix := range suffixes {
		if err := os.Remove(aside + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove earlier set-aside store: %w", err)
		}
	}
	// Move the sidecars with the database so the old store retains its WAL
	// and the new store cannot replay it.
	for _, suffix := range suffixes {
		if err := os.Rename(path+suffix, aside+suffix); err != nil {
			if suffix != "" && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("set aside store: %w", err)
		}
	}
	return nil
}

func inspect(ctx context.Context, path, repository string) (Identity, error) {
	var identity Identity
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return identity, fmt.Errorf("%w: %q", ErrStoreMissing, path)
	case err != nil:
		return identity, fmt.Errorf("%w: %w", ErrStoreUnreadable, err)
	case !info.Mode().IsRegular():
		return identity, fmt.Errorf("%w: %q is not a regular file", ErrStoreUnreadable, path)
	case info.Size() == 0:
		return identity, fmt.Errorf("%w: %q is zero-length", ErrStoreEmpty, path)
	}

	// SQLite must be able to see the WAL of a restored store during inspection.
	db, err := openDatabase(path, "ro")
	if err != nil {
		return identity, fmt.Errorf("%w: %q: %w", ErrStoreUnreadable, path, err)
	}
	defer func() { _ = db.Close() }()
	if err := quickCheck(ctx, db); err != nil {
		return identity, fmt.Errorf("%w: %q: %w", ErrStoreUnreadable, path, err)
	}

	var tables int
	var hasRecordTable bool
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*), EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'store_init')
		FROM sqlite_schema WHERE type = 'table'
	`).Scan(&tables, &hasRecordTable); err != nil {
		return identity, fmt.Errorf("%w: inspect tables in %q: %w", ErrStoreUnreadable, path, err)
	}
	if tables == 0 {
		return identity, fmt.Errorf("%w: %q has no tables", ErrStoreEmpty, path)
	}
	if !hasRecordTable {
		return identity, fmt.Errorf("%w: %q has no initialisation record", ErrStoreUninitialised, path)
	}

	var createdAt int64
	err = db.QueryRowContext(ctx, "SELECT store_id, repository, created_at FROM store_init WHERE id = 1").
		Scan(&identity.StoreID, &identity.Repository, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Identity{}, fmt.Errorf("%w: %q has no initialisation record", ErrStoreUninitialised, path)
	}
	if err != nil {
		return Identity{}, fmt.Errorf("%w: read initialisation record in %q: %w", ErrStoreUnreadable, path, err)
	}
	if !strings.EqualFold(identity.Repository, repository) {
		return Identity{}, fmt.Errorf("%w: %q serves %q, expected %q", ErrStoreForeign, path, identity.Repository, repository)
	}
	identity.CreatedAt = time.Unix(0, createdAt).UTC()
	return identity, nil
}

func quickCheck(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		return errors.Join(errors.New("quick check returned no result"), rows.Err())
	}
	var result string
	if err := rows.Scan(&result); err != nil {
		return err
	}
	if result != "ok" || rows.Next() {
		return fmt.Errorf("quick check expected a single row with ok, first row was %q", result)
	}
	return rows.Err()
}

func openDatabase(path, mode string) (*sql.DB, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=" + mode}
	// Deliberate duplication: runner/state.go opens its own SQLite database.
	// Share the open only if the runner needs this store's checks.
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	// Serialize local transactions so their read-to-write upgrades cannot race.
	db.SetMaxOpenConns(1)
	return db, nil
}

func initialize(ctx context.Context, db *sql.DB, identity *Identity) error {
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

	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS store_init (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			store_id TEXT NOT NULL,
			repository TEXT NOT NULL,
			created_at INTEGER NOT NULL
		)
	`); err != nil {
		return err
	}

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
		CREATE TABLE IF NOT EXISTS counter_resets (
			work_item TEXT NOT NULL,
			key TEXT NOT NULL,
			sequence INTEGER NOT NULL,
			generation INTEGER NOT NULL,
			recorded_at INTEGER NOT NULL,
			PRIMARY KEY (work_item, key)
		);
		CREATE TABLE IF NOT EXISTS issue_ceilings (
			issue INTEGER NOT NULL,
			boundary INTEGER NOT NULL,
			first_grant TEXT NOT NULL,
			initial_risky INTEGER NOT NULL,
			initial_dollars REAL NOT NULL,
			risky INTEGER NOT NULL,
			dollars REAL NOT NULL,
			PRIMARY KEY (issue, boundary)
		);
		CREATE UNIQUE INDEX IF NOT EXISTS attempts_generation
			ON attempts(json_extract(data, '$.work_item'), json_extract(data, '$.generation'));
		CREATE INDEX IF NOT EXISTS attempts_evidence ON attempts(id, `+attemptEvidenceColumns+`);
		CREATE TABLE IF NOT EXISTS filing_standing (
			filing_id TEXT NOT NULL,
			standing INTEGER NOT NULL,
			PRIMARY KEY (standing, filing_id)
		);
		CREATE INDEX IF NOT EXISTS filing_standing_by_filing ON filing_standing(filing_id);
		CREATE TABLE IF NOT EXISTS attempt_events (
			attempt_id TEXT NOT NULL,
			sequence INTEGER NOT NULL,
			kind TEXT NOT NULL,
			data BLOB NOT NULL,
			PRIMARY KEY (attempt_id, sequence)
		);
		CREATE INDEX IF NOT EXISTS attempt_events_evidence
			ON attempt_events(attempt_id, sequence, kind, `+endEventEvidence+`, `+terminalEventCause+`)
			WHERE `+evidenceEventKinds+`;
		CREATE TABLE IF NOT EXISTS attempt_logs (
			attempt_id TEXT NOT NULL,
			offset INTEGER NOT NULL,
			data BLOB NOT NULL,
			PRIMARY KEY (attempt_id, offset)
		);
		CREATE TABLE IF NOT EXISTS attempt_round_files (
			attempt_id TEXT NOT NULL,
			round INTEGER NOT NULL CHECK (round >= 1),
			name TEXT NOT NULL,
			data BLOB NOT NULL,
			PRIMARY KEY (attempt_id, round, name)
		);
		CREATE TABLE IF NOT EXISTS attempt_world_calls (
			attempt_id TEXT NOT NULL,
			number INTEGER NOT NULL CHECK (number >= 1),
			offset INTEGER NOT NULL,
			size INTEGER NOT NULL,
			data BLOB NOT NULL,
			PRIMARY KEY (attempt_id, number, offset)
		);
		CREATE TABLE IF NOT EXISTS machine_records (
			digest TEXT PRIMARY KEY NOT NULL,
			runner TEXT NOT NULL,
			record BLOB NOT NULL,
			recorded_at INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS attempt_command_results (
			attempt_id TEXT NOT NULL,
			number INTEGER NOT NULL CHECK (number >= 1),
			name TEXT NOT NULL,
			outcome TEXT NOT NULL,
			exit_status INTEGER NOT NULL,
			machine_digest TEXT NOT NULL,
			recorded_at INTEGER NOT NULL,
			PRIMARY KEY (attempt_id, number)
		);
		-- A separate table keeps existing stores and older binaries' positional inserts usable.
		CREATE TABLE IF NOT EXISTS attempt_host_command_results (
			attempt_id TEXT NOT NULL,
			number INTEGER NOT NULL CHECK (number >= 1),
			PRIMARY KEY (attempt_id, number)
		);
		CREATE TABLE IF NOT EXISTS attempt_pushes (
			attempt_id TEXT NOT NULL,
			number INTEGER NOT NULL CHECK (number >= 1),
			commit_hash TEXT NOT NULL,
			replaces TEXT NOT NULL,
			kind TEXT NOT NULL,
			outcome TEXT NOT NULL,
			recorded_at INTEGER NOT NULL,
			PRIMARY KEY (attempt_id, number)
		);
		CREATE TABLE IF NOT EXISTS commit_environments (
			commit_hash TEXT PRIMARY KEY NOT NULL,
			environment TEXT NOT NULL CHECK (environment <> ''),
			recorded_at INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS branch_activity (
			id INTEGER PRIMARY KEY,
			ref TEXT NOT NULL,
			after TEXT NOT NULL,
			actor_id INTEGER NOT NULL,
			type TEXT NOT NULL,
			recorded_at INTEGER NOT NULL
		);
		CREATE INDEX IF NOT EXISTS branch_activity_by_after ON branch_activity(after);
		CREATE TABLE IF NOT EXISTS head_waits (
			work_item TEXT PRIMARY KEY,
			branch TEXT NOT NULL,
			head TEXT NOT NULL,
			since INTEGER NOT NULL
		);
	`); err != nil {
		return err
	}
	// Rebuild from the current snapshots on every open, including stores
	// whose filings were written by a binary that did not maintain the index.
	if _, err := tx.ExecContext(ctx, "DELETE FROM filing_standing"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, insertFilingStanding); err != nil {
		return err
	}
	if identity != nil {
		if _, err := tx.ExecContext(ctx, "INSERT INTO store_init (id, store_id, repository, created_at) VALUES (1, ?, ?, ?)",
			identity.StoreID, identity.Repository, identity.CreatedAt.UnixNano()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Standing zero indexes a filing with a pending creation.
// Deliberate duplication: filing/workflows.go tests the pending predicate in Go.
// Share it if pending creation gains another condition.
const insertFilingStanding = `
	INSERT INTO filing_standing (filing_id, standing)
	SELECT DISTINCT filing_id, standing
	FROM (
		SELECT filings.id AS filing_id,
			CASE
				WHEN draft.type <> 'object' THEN NULL
				WHEN CAST(json_extract(draft.value, '$.standing') AS INTEGER) > 0
					THEN CAST(json_extract(draft.value, '$.standing') AS INTEGER)
				WHEN COALESCE(json_extract(draft.value, '$.match'), 0) = 0
					AND COALESCE(json_extract(draft.value, '$.standing'), 0) = 0
					AND json_extract(draft.value, '$.create.intent_at') <> '0001-01-01T00:00:00Z'
					THEN 0
			END AS standing
		FROM filings
		CROSS JOIN json_each(NULLIF(CAST(filings.data AS TEXT), ''), '$.drafts') AS draft
	)
	WHERE standing IS NOT NULL
`

func indexFiling(ctx context.Context, tx *sql.Tx, id string) error {
	// Replace all entries for this snapshot so repeated indexing gives the same result.
	if _, err := tx.ExecContext(ctx, "DELETE FROM filing_standing WHERE filing_id = ?", id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, insertFilingStanding+" AND filing_id = ?", id)
	return err
}

// Close releases the database after its users have stopped.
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
	return s.write(ctx, key, change, nil)
}

func (s *Store) write(ctx context.Context, key Key, change Change, admit func() bool) (bool, error) {
	if key.Kind == Attempt {
		return false, errors.New("use GrantAttempt, ExpireAttempt, EndAttempt, SettleApplied or the push methods to change an attempt")
	}
	if !key.valid() {
		return false, fmt.Errorf("invalid resource key %v", key)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	return s.commitChange(ctx, tx, key, change, admit)
}

// UpdateBudgetFromAttempts writes a budget snapshot using the attempt records
// from the same transaction. update must not call back into the store, and
// returning nil data leaves the snapshot unchanged.
func (s *Store) UpdateBudgetFromAttempts(ctx context.Context, id string, update func(Resource, []AttemptRecord) (json.RawMessage, error)) error {
	key := Key{Kind: Budget, ID: id}
	if !key.valid() {
		return fmt.Errorf("invalid resource key %v", key)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	row, err := readResource(ctx, tx, key)
	if err != nil {
		return err
	}
	attempts, err := readAttempts(ctx, tx)
	if err != nil {
		return err
	}
	data, err := update(row, attempts)
	if err != nil || data == nil {
		return err
	}
	_, err = s.commitChange(ctx, tx, key, Change{ExpectedRevision: row.Revision, Phase: row.Phase, Data: data}, nil)
	return err
}

func (s *Store) commitChange(ctx context.Context, tx *sql.Tx, key Key, change Change, admit func() bool) (bool, error) {
	if len(change.Data) != 0 && !json.Valid(change.Data) {
		return false, errors.New("resource data must be JSON")
	}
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
	if change.RecordEvent && change.Cause == "" {
		return false, errors.New("recorded change requires a cause")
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
	if phaseChanged || change.RecordEvent {
		if err := appendPhaseEvent(ctx, tx, key, current.Phase, change.Phase, change.Cause); err != nil {
			return false, err
		}
	}
	if key.Kind == Filing {
		if err := indexFiling(ctx, tx, key.ID); err != nil {
			return false, err
		}
	}
	committed, err := s.commitIfAdmitted(tx, admit)
	if !committed {
		return false, err
	}

	s.notify(key)
	return true, nil
}

// commitIfAdmitted checks admit under mu and keeps it held through commit.
// The caller defers rollback and only notifies once this method returns.
func (s *Store) commitIfAdmitted(tx *sql.Tx, admit func() bool) (bool, error) {
	if admit != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !admit() {
			return false, nil
		}
	}
	err := tx.Commit()
	return err == nil, err
}

// RecordEvent appends an observation in the resource's current phase.
func (s *Store) RecordEvent(ctx context.Context, key Key, cause string) error {
	// Callers detect repeats at the destination before recording an observation.
	_, err := s.recordEvent(ctx, key, "", cause)
	return err
}

// RecordEventOnce appends an observation like RecordEvent unless the step is
// already recorded for the resource, and reports whether it appended. The step
// is committed with the event, so a repeat after a crash, a lost response or a
// second reconcile of the same observation records nothing.
func (s *Store) RecordEventOnce(ctx context.Context, key Key, step, cause string) (bool, error) {
	if step == "" {
		return false, fmt.Errorf("event for resource key %v needs a step", key)
	}
	return s.recordEvent(ctx, key, step, cause)
}

func (s *Store) recordEvent(ctx context.Context, key Key, step, cause string) (bool, error) {
	if !key.valid() || cause == "" {
		return false, fmt.Errorf("invalid event for resource key %v", key)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	if step != "" {
		recorded, err := stepRecorded(ctx, tx, key, step)
		if err != nil || recorded {
			return false, err
		}
	}
	current, err := readResource(ctx, tx, key)
	if err != nil {
		return false, err
	}
	if current.Revision == 0 {
		return false, fmt.Errorf("resource %v does not exist", key)
	}
	if step != "" {
		if _, err := tx.ExecContext(ctx, "INSERT INTO steps (kind, resource_id, step) VALUES (?, ?, ?)",
			key.Kind, key.ID, step); err != nil {
			return false, err
		}
	}
	if err := appendPhaseEvent(ctx, tx, key, current.Phase, current.Phase, cause); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func appendPhaseEvent(ctx context.Context, tx *sql.Tx, key Key, from, to, cause string) error {
	_, _, err := insertPhaseEvent(ctx, tx, key, from, to, cause)
	return err
}

func insertPhaseEvent(ctx context.Context, tx *sql.Tx, key Key, from, to, cause string) (sql.Result, time.Time, error) {
	at := time.Now().UTC()
	result, err := tx.ExecContext(ctx, `
		INSERT INTO events (kind, resource_id, from_phase, to_phase, cause, recorded_at) VALUES (?, ?, ?, ?, ?, ?)
	`, key.Kind, key.ID, from, to, cause, at.UnixNano())
	return result, at, err
}

// Subscribe registers an enqueue callback. It runs under the store's
// subscription lock and must return promptly without calling back into the store.
func (s *Store) Subscribe(enqueue func(Key)) (unsubscribe func()) {
	sub := &subscriber{enqueue: enqueue}
	s.mu.Lock()
	s.subscribers[sub] = struct{}{}
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.subscribers, sub)
		s.mu.Unlock()
	}
}

// Requeue schedules reconciliation for keys affected by an external change.
func (s *Store) Requeue(keys ...Key) { s.notify(keys...) }

// Store writes notify after commit. The startup scan recovers a notification
// lost between commit and enqueue.
func (s *Store) notify(keys ...Key) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subscribers {
		for _, key := range keys {
			sub.enqueue(key)
		}
	}
}

func (s *Store) keys(ctx context.Context, kind Kind) ([]Key, error) {
	return s.queryKeys(ctx, kind, "SELECT id FROM "+string(kind))
}

func (s *Store) queryKeys(ctx context.Context, kind Kind, query string, args ...any) ([]Key, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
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

// List returns the keys of one resource kind.
func (s *Store) List(ctx context.Context, kind Kind) ([]Key, error) {
	if !kind.valid() {
		return nil, fmt.Errorf("invalid resource kind %q", kind)
	}
	return s.keys(ctx, kind)
}

// FilingKeys returns the keys of filings that name the standing issue or hold
// a pending creation.
func (s *Store) FilingKeys(ctx context.Context, standing int) ([]Key, error) {
	if standing <= 0 {
		return nil, fmt.Errorf("invalid standing issue number %d", standing)
	}
	return s.queryKeys(ctx, Filing, `
		SELECT DISTINCT filing_id
		FROM filing_standing
		WHERE standing IN (0, ?)
		ORDER BY filing_id
	`, standing)
}

// WorkItemView is the issue number and stored phase of a WorkItem.
type WorkItemView struct {
	Issue int
	Phase string
}

// ListWorkItems returns up to limit unfinished WorkItems in ascending issue
// order after the cursor. WorkItem IDs are issue numbers, as set by IssueKey.
func (s *Store) ListWorkItems(ctx context.Context, after int64, limit int) ([]WorkItemView, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT CAST(id AS INTEGER) AS issue, phase
		FROM `+string(WorkItem)+`
		WHERE phase <> ? AND CAST(id AS INTEGER) > ?
		ORDER BY issue
		LIMIT ?
	`, WorkItemDone, after, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var items []WorkItemView
	for rows.Next() {
		var item WorkItemView
		if err := rows.Scan(&item.Issue, &item.Phase); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// Event records a resource phase change or an observation within a phase.
type Event struct {
	Sequence        int64
	Kind            Kind
	ResourceID      string
	From, To, Cause string
	RecordedAt      time.Time
}

// Events returns the resource's events in the order they were committed.
func (s *Store) Events(ctx context.Context, key Key) ([]Event, error) {
	if !key.valid() {
		return nil, fmt.Errorf("invalid resource key %v", key)
	}
	return s.EventsAfter(ctx, key.Kind, key.ID, 0, 0)
}

// ErrInvalidEventFilter means the event query names an invalid resource filter.
var ErrInvalidEventFilter = errors.New("invalid event filter")

// EventsAfter returns events after a sequence, oldest first.
// An empty kind or ID leaves that filter unset. A nonpositive limit is unbounded.
func (s *Store) EventsAfter(ctx context.Context, kind Kind, id string, after int64, limit int) ([]Event, error) {
	if kind == "" && id != "" || kind != "" && !kind.valid() {
		return nil, fmt.Errorf("%w: kind %q, resource ID %q", ErrInvalidEventFilter, kind, id)
	}

	query := `SELECT sequence, kind, resource_id, from_phase, to_phase, cause, recorded_at
		FROM events WHERE sequence > ?`
	args := []any{after}
	if kind != "" {
		query += " AND kind = ?"
		args = append(args, kind)
	}
	if id != "" {
		query += " AND resource_id = ?"
		args = append(args, id)
	}
	query += " ORDER BY sequence"
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var events []Event
	for rows.Next() {
		var event Event
		var recordedAt int64
		if err := rows.Scan(&event.Sequence, &event.Kind, &event.ResourceID,
			&event.From, &event.To, &event.Cause, &recordedAt); err != nil {
			return nil, err
		}
		event.RecordedAt = time.Unix(0, recordedAt).UTC()
		events = append(events, event)
	}
	return events, rows.Err()
}

// resyncKeys lists the keys a controller should reconcile after a restart or
// on its periodic pass. A WorkItem with a push awaiting its branch move
// counts even before the store holds a WorkItem resource for it.
func (s *Store) resyncKeys(ctx context.Context, kind Kind) ([]Key, error) {
	if kind == Scope {
		return []Key{ScopeKey}, nil
	}
	keys, err := s.keys(ctx, kind)
	if err != nil {
		return nil, err
	}
	if kind == Release {
		return append(keys, ReleaseKey), nil
	}
	if kind != WorkItem {
		return keys, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT json_extract(a.data, '$.work_item')
		FROM attempt_pushes p JOIN attempts a ON a.id = p.attempt_id
		WHERE p.outcome = ?
	`, PushPending)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	seen := make(map[Key]bool, len(keys))
	for _, key := range keys {
		seen[key] = true
	}
	for rows.Next() {
		key := Key{Kind: kind}
		if err := rows.Scan(&key.ID); err != nil {
			return nil, err
		}
		if !seen[key] {
			keys = append(keys, key)
		}
	}
	return keys, rows.Err()
}
