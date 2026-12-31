package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/pathname"
)

type phase string

const (
	waiting phase = "waiting"
	started phase = "started"
	ended   phase = "ended"
)

type parkedRepair struct {
	brief   string
	session *agent.Session
	result  *apiv1.AttemptResult
}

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

// pushEnvironmentsTable keeps the checked environment with each passing push.
// It is a table of its own because an existing runner.db is not migrated.
const pushEnvironmentsTable = `CREATE TABLE IF NOT EXISTS push_environments (
	attempt_id TEXT NOT NULL,
	number INTEGER NOT NULL,
	environment TEXT NOT NULL,
	PRIMARY KEY (attempt_id, number)
)`

// workItemsTable records each work item the runner holds a directory for, so the
// disk reconcile pass can tell a released item from an open one. It is a table of
// its own because an existing runner.db is not migrated.
const workItemsTable = `CREATE TABLE IF NOT EXISTS work_items (
	work_item TEXT PRIMARY KEY NOT NULL,
	released INTEGER NOT NULL
)`

// The uses record every tree realised for a work item or world until its
// owner is forgotten.
const environmentUsesTable = `CREATE TABLE IF NOT EXISTS environment_uses (
	tree TEXT NOT NULL,
	work_item TEXT NOT NULL,
	PRIMARY KEY (tree, work_item)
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
		// Replay uses the last turn's original resume reference and usage
		// baseline, even if the process ended after uploading a snapshot.
		_, err = db.Exec(`CREATE TABLE IF NOT EXISTS delivery_turns (
			attempt_id TEXT PRIMARY KEY NOT NULL,
			events_base INTEGER NOT NULL,
			resume TEXT NOT NULL,
			usage_base BLOB
		)`)
	}
	if err == nil {
		_, err = db.Exec(`CREATE TABLE IF NOT EXISTS read_repairs (
			attempt_id TEXT PRIMARY KEY NOT NULL,
			brief TEXT NOT NULL,
			session TEXT,
			result BLOB NOT NULL
		)`)
	}
	if err == nil {
		_, err = db.Exec(rebaseTurnsTable)
	}
	if err == nil {
		_, err = db.Exec(rebaseFixesTable)
	}
	if err == nil {
		_, err = db.Exec(rebaseUsageTable)
	}
	if err == nil {
		// Only the launch's declared paths survive a restart. The values
		// and the history of refreshes live in memory.
		_, err = db.Exec(`CREATE TABLE IF NOT EXISTS attempt_signins (
			attempt_id TEXT PRIMARY KEY NOT NULL,
			paths BLOB NOT NULL
		)`)
	}
	if err == nil {
		// Use a separate table because an existing runner.db is not migrated.
		_, err = db.Exec(`CREATE TABLE IF NOT EXISTS attempt_launch_failures (
			attempt_id TEXT PRIMARY KEY NOT NULL
		)`)
	}
	if err == nil {
		_, err = db.Exec(environmentsSchema)
	}
	if err == nil {
		_, err = db.Exec(workItemsTable)
	}
	if err == nil {
		_, err = db.Exec(commandResultsSchema)
	}
	if err == nil {
		_, err = db.Exec(worldsTable)
	}
	if err == nil {
		_, err = db.Exec(runnerEventsTable)
	}
	if err == nil {
		_, err = db.Exec(keptWorldsTable)
	}
	if err == nil {
		_, err = db.Exec(developmentWorldsTable)
	}
	if err == nil {
		_, err = db.Exec(journeyWorldsTable)
	}
	if err == nil {
		_, err = db.Exec(attemptWorldRecordsTable)
	}
	if err == nil {
		err = initEnvironmentUses(db)
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	// A push is numbered per attempt and outlives the attempt's own row: a
	// salvage push can follow the acknowledgement of its result. An intent is
	// recorded before git runs, so a crash repeats the push, which is safe.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS pushes (
		attempt_id TEXT NOT NULL,
		number INTEGER NOT NULL CHECK (number >= 1),
		generation INTEGER NOT NULL,
		work_item TEXT NOT NULL,
		commit_hash TEXT NOT NULL,
		start_head TEXT NOT NULL,
		kind TEXT NOT NULL CHECK (kind IN ('passing', 'salvage')),
		state TEXT NOT NULL CHECK (state IN ('intent', 'pushed', 'acked')),
		moved INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (attempt_id, number)
	)`)
	if err == nil {
		_, err = db.Exec(pushEnvironmentsTable)
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

const worldsTable = `CREATE TABLE IF NOT EXISTS worlds (
	id TEXT PRIMARY KEY NOT NULL,
	attempt_id TEXT NOT NULL,
	released INTEGER NOT NULL DEFAULT 0,
	up_output BLOB,
	clean_argv BLOB NOT NULL,
	clean_timeout_millis INTEGER NOT NULL,
	shell TEXT NOT NULL,
	cache_variable TEXT NOT NULL,
	command_timeout_millis INTEGER NOT NULL
)`

// keptWorldsTable records a world's hold independently of its starting attempt.
// It is a table of its own because an existing runner.db is not migrated.
const keptWorldsTable = `CREATE TABLE IF NOT EXISTS kept_worlds (
	world_id TEXT PRIMARY KEY NOT NULL,
	work_item TEXT NOT NULL,
	deadline_millis INTEGER NOT NULL,
	vm_slots INTEGER NOT NULL,
	bound_attempt TEXT
)`

const developmentWorldsTable = `CREATE TABLE IF NOT EXISTS development_worlds (
	world_id TEXT PRIMARY KEY NOT NULL,
	attempt_id TEXT NOT NULL,
	vm_slots INTEGER NOT NULL
)`

// journeyWorldsTable stores VM counts separately because existing runner
// databases keep their worlds table unchanged.
const journeyWorldsTable = `CREATE TABLE IF NOT EXISTS journey_worlds (
	world_id TEXT PRIMARY KEY NOT NULL,
	vm_slots INTEGER NOT NULL
)`

// The mounted record directory belongs to the attempt and can outlive its
// world. It is a table of its own because an existing runner.db is not migrated.
const attemptWorldRecordsTable = `CREATE TABLE IF NOT EXISTS attempt_world_records (
	attempt_id TEXT PRIMARY KEY NOT NULL,
	directory TEXT NOT NULL
)`

func (r *Runner) saveWorldRecords(ctx context.Context, id, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, hostManagerTimeout)
	defer cancel()
	// A repeated launch before the attempt starts replaces its mount choice.
	_, err := r.db.ExecContext(ctx, `INSERT INTO attempt_world_records VALUES (?, ?)
		ON CONFLICT(attempt_id) DO UPDATE SET directory = excluded.directory`, id, dir)
	return err
}

func (r *Runner) loadWorldRecords(ctx context.Context, id string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, hostManagerTimeout)
	defer cancel()
	var dir string
	err := r.db.QueryRowContext(ctx, "SELECT directory FROM attempt_world_records WHERE attempt_id = ?", id).Scan(&dir)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return dir, err
}

func (r *Runner) loadWorldSlots() error {
	ctx, cancel := context.WithTimeout(context.Background(), hostManagerTimeout)
	defer cancel()
	// A release mark can survive a failed cleanup. Its slots stay held until
	// teardown deletes the record.
	worlds, err := r.loadWorlds(ctx)
	if err != nil {
		return err
	}
	for _, w := range worlds {
		if w.develop {
			r.developVM[w.id] = &developmentWorld{attempt: w.attempt, vm: w.vm}
		} else {
			r.worldVM[w.id] = worldSlots{start: w.attempt, vm: w.vm}
		}
	}
	return nil
}

// initEnvironmentUses conservatively gives each held item a use of every
// pre-existing environment. The old rows do not say which trees an item used
// across its rounds. Forgetting the item drops its inferred uses along with
// its recorded ones. The presence of the table detects a completed upgrade.
func initEnvironmentUses(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'environment_uses'
	)`).Scan(&exists); err != nil || exists {
		return err
	}
	if _, err := tx.Exec(environmentUsesTable); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO environment_uses (tree, work_item)
		SELECT tree, work_item FROM environments CROSS JOIN work_items`); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *Runner) loadAttempts() error {
	rows, err := r.db.Query(`SELECT id, lease, phase, stop_requested, attempts.result, events_total, events_acked,
		log_total, log_acked, usage_latest, usage_held, events_base, resume, usage_base, paths,
		attempt_launch_failures.attempt_id IS NOT NULL,
		read_repairs.brief, read_repairs.session, read_repairs.result
		FROM attempts LEFT JOIN delivery_turns ON id = delivery_turns.attempt_id
		LEFT JOIN attempt_signins ON id = attempt_signins.attempt_id
		LEFT JOIN attempt_launch_failures ON id = attempt_launch_failures.attempt_id
		LEFT JOIN read_repairs ON id = read_repairs.attempt_id AND phase = ? ORDER BY id`, waiting)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var lease, result, usage, baseUsage, paths, repairResult []byte
		var base sql.NullInt64
		var resume, repairBrief, repairSession sql.NullString
		a := &attempt{lease: &apiv1.Lease{}}
		if err := rows.Scan(&id, &lease, &a.phase, &a.stopRequested, &result,
			&a.eventsTotal, &a.eventsAcked, &a.logTotal, &a.logAcked, &usage, &a.usageHeld,
			&base, &resume, &baseUsage, &paths, &a.launchFailed, &repairBrief, &repairSession, &repairResult); err != nil {
			return err
		}
		if err := proto.Unmarshal(lease, a.lease); err != nil {
			return err
		}
		if a.lease.GetAttemptId() != id {
			return fmt.Errorf("attempt %q has a different lease identity", id)
		}
		if paths != nil {
			if err := json.Unmarshal(paths, &a.signIn.needs.CredentialPaths); err != nil {
				return err
			}
			a.signIn.declared = true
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
		if base.Valid {
			a.turn = &deliveryTurn{eventsBase: base.Int64}
			if resume.String != "" {
				session := agent.Session(resume.String)
				a.turn.resume = &session
			}
			if len(baseUsage) != 0 {
				a.turn.usageBase = &apiv1.UsageSnapshot{}
				if err := proto.Unmarshal(baseUsage, a.turn.usageBase); err != nil {
					return err
				}
			}
		}
		if repairBrief.Valid {
			repair := &parkedRepair{brief: repairBrief.String, result: &apiv1.AttemptResult{}}
			if repairSession.Valid {
				session := agent.Session(repairSession.String)
				repair.session = &session
			}
			if err := proto.Unmarshal(repairResult, repair.result); err != nil {
				return err
			}
			a.readRepair = repair
			// If all events were acknowledged, preparation can write a
			// terminal event without replaying the first turn.
			a.eventSequence = a.eventsTotal
		}
		r.attempts[id] = a
		if a.phase == waiting {
			r.enqueue(a)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return r.loadRebaseState()
}

func (r *Runner) loadRebaseState() error {
	rows, err := r.db.Query(`SELECT t.attempt_id, role, original, conflicted, git_dir, status, tree, repair, session, prior_final,
		COALESCE(f.report, '') FROM rebase_turns AS t
		LEFT JOIN rebase_fixes AS f ON f.attempt_id = t.attempt_id AND t.role = ?
		ORDER BY t.rowid`, fixerRole)
	if err != nil {
		return err
	}
	defer func(rows *sql.Rows) { _ = rows.Close() }(rows)
	for rows.Next() {
		var id string
		turn := &rebaseTurn{}
		if err := rows.Scan(&id, &turn.role, &turn.original, &turn.conflicted, &turn.gitDir, &turn.status,
			&turn.tree, &turn.repair, &turn.session, &turn.priorFinal, &turn.report); err != nil {
			return err
		}
		a := r.attempts[id]
		if a == nil {
			return fmt.Errorf("rebase turn for unknown attempt %s", id)
		}
		a.rememberRebaseTurn(turn)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	rows, err = r.db.Query("SELECT attempt_id, usage FROM rebase_usage")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			return err
		}
		a := r.attempts[id]
		if a == nil {
			return fmt.Errorf("rebase usage for unknown attempt %s", id)
		}
		usage := &apiv1.TurnUsage{}
		if err := proto.Unmarshal(data, usage); err != nil {
			return err
		}
		a.rememberTurnUsage(usage)
	}
	return rows.Err()
}

// A resolver row is keyed by the original conflicting commit even when its
// rewritten parent and marker labels change during replay. The fixer uses
// the lease's start head as its key and keeps the tip that failed the check.
const rebaseTurnsTable = `CREATE TABLE IF NOT EXISTS rebase_turns (
	attempt_id TEXT NOT NULL,
	role TEXT NOT NULL,
	original TEXT NOT NULL,
	conflicted TEXT NOT NULL,
	git_dir TEXT NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('running', 'resolved', 'handed-over')),
	tree TEXT NOT NULL,
	repair TEXT NOT NULL,
	session TEXT NOT NULL,
	prior_final INTEGER NOT NULL,
	PRIMARY KEY (attempt_id, role, original)
)`

const rebaseUsageTable = `CREATE TABLE IF NOT EXISTS rebase_usage (
	attempt_id TEXT NOT NULL,
	role TEXT NOT NULL,
	usage BLOB NOT NULL,
	PRIMARY KEY (attempt_id, role)
)`

// Keep the first check report with the fixer turn without altering existing
// rebase_turns tables.
const rebaseFixesTable = `CREATE TABLE IF NOT EXISTS rebase_fixes (
	attempt_id TEXT PRIMARY KEY NOT NULL,
	report TEXT NOT NULL
)`

func writeRebaseTurn(db stateWriter, id string, turn *rebaseTurn) error {
	_, err := db.Exec(`INSERT INTO rebase_turns VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(attempt_id, role, original) DO UPDATE SET status=excluded.status,
			tree=excluded.tree, repair=excluded.repair, session=excluded.session, prior_final=excluded.prior_final`,
		id, turn.role, turn.original, turn.conflicted, turn.gitDir, turn.status, turn.tree, turn.repair, turn.session, turn.priorFinal)
	return err
}

func writeRebaseUsage(db stateWriter, id string, usage *apiv1.TurnUsage) error {
	data, err := proto.Marshal(usage)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO rebase_usage VALUES (?, ?, ?)
		ON CONFLICT(attempt_id, role) DO UPDATE SET usage=excluded.usage`, id, usage.GetRole(), data)
	return err
}

// saveSignInPaths records only the paths. Repeating it replaces the
// declaration at the same attempt identity before its next turn starts.
func (r *Runner) saveSignInPaths(a *attempt) error {
	paths, err := json.Marshal(a.signIn.needs.CredentialPaths)
	if err != nil {
		return err
	}
	_, err = r.db.Exec(`INSERT INTO attempt_signins VALUES (?, ?)
		ON CONFLICT(attempt_id) DO UPDATE SET paths=excluded.paths`, a.lease.GetAttemptId(), paths)
	return err
}

// saveLaunchFailure records the latest start failure. An existing row makes a repeat a no-op.
func (r *Runner) saveLaunchFailure(id string) error {
	_, err := r.db.Exec(`INSERT INTO attempt_launch_failures VALUES (?)
		ON CONFLICT(attempt_id) DO NOTHING`, id)
	return err
}

// clearLaunchFailure discards the previous turn's failure. Repeating the delete leaves no row.
func (r *Runner) clearLaunchFailure(id string) error {
	_, err := r.db.Exec("DELETE FROM attempt_launch_failures WHERE attempt_id = ?", id)
	return err
}

// saveDeliveryTurn runs under mu before starting the unit. Repeating the
// write for the same event base keeps the same replay inputs.
func saveDeliveryTurn(db stateWriter, id string, turn *deliveryTurn) error {
	var resume string
	if turn.resume != nil {
		resume = string(*turn.resume)
	}
	usage, err := proto.Marshal(turn.usageBase)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO delivery_turns VALUES (?, ?, ?, ?)
		ON CONFLICT(attempt_id) DO UPDATE SET events_base=excluded.events_base,
			resume=excluded.resume, usage_base=excluded.usage_base`, id, turn.eventsBase, resume, usage)
	return err
}

// saveAttempt runs under mu. The lease ID identifies the row across every transition and retry.
func (r *Runner) saveAttempt(a *attempt) error {
	return writeAttempt(r.db, a)
}

// parkReadRepair commits the waiting phase and usage baseline with the repair.
// Repeating the write replaces the input under the same attempt ID.
func (r *Runner) parkReadRepair(a *attempt) error {
	repair := a.readRepair
	result, err := proto.Marshal(repair.result)
	if err != nil {
		return err
	}
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT INTO read_repairs VALUES (?, ?, ?, ?)
		ON CONFLICT(attempt_id) DO UPDATE SET brief=excluded.brief, session=excluded.session, result=excluded.result`,
		a.lease.GetAttemptId(), repair.brief, repair.session, result); err != nil {
		return err
	}
	if err := writeAttempt(tx, a); err != nil {
		return err
	}
	return tx.Commit()
}

// stateWriter lets a push and its successful result share one transaction.
type stateWriter interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
}

func writeAttempt(db stateWriter, a *attempt) error {
	lease, err := proto.Marshal(a.lease)
	if err != nil {
		return err
	}
	// Both sync and the upload fallback replay the same durable result,
	// including its kind, after a restart.
	if a.result != nil && a.result.GetKind() != a.lease.GetKind() {
		a.result.Kind = a.lease.GetKind()
	}
	result, err := proto.Marshal(a.result)
	if err != nil {
		return err
	}
	usage, err := proto.Marshal(a.usageLatest)
	if err != nil {
		return err
	}
	_, err = db.Exec(`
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
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.recordRoundFilesLocked(id, round, files)
}

// recordRoundFilesLocked runs with mu held.
func (r *Runner) recordRoundFilesLocked(id string, round int64, files map[string][]byte) error {
	if round < 1 || len(files) == 0 {
		return errors.New("round files require a positive round and at least one file")
	}
	// The control plane refuses these names, so a round holding one would
	// block every later upload. Refuse it here, before anything is kept.
	for name := range files {
		if !pathname.ValidComponent(name) {
			return fmt.Errorf("round file name %q is not a single path component", name)
		}
	}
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
	// Deliberate duplication: takeInLeases in runner/runner.go, forgetAttempt and forgetWorkItemLocked
	// also manage their own transactions. Share the wrapper if runner.db
	// transactions need a common cancellation or retry policy.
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
	// Deliberate duplication: takeInLeases in runner/runner.go, recordRoundFiles and forgetWorkItemLocked
	// also manage their own transactions. Share the wrapper if runner.db
	// transactions need a common cancellation or retry policy.
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, query := range []string{
		"DELETE FROM attempts WHERE id = ?",
		"DELETE FROM round_files WHERE attempt_id = ?",
		"DELETE FROM delivery_turns WHERE attempt_id = ?",
		"DELETE FROM read_repairs WHERE attempt_id = ?",
		"DELETE FROM rebase_turns WHERE attempt_id = ?",
		"DELETE FROM rebase_fixes WHERE attempt_id = ?",
		"DELETE FROM rebase_usage WHERE attempt_id = ?",
		"DELETE FROM attempt_signins WHERE attempt_id = ?",
		"DELETE FROM attempt_launch_failures WHERE attempt_id = ?",
		"DELETE FROM runner_events WHERE attempt_id = ?",
		"DELETE FROM attempt_world_records WHERE attempt_id = ?",
		"DELETE FROM command_results WHERE attempt_id = ?",
		"DELETE FROM host_command_results WHERE attempt_id = ?",
		"DELETE FROM command_result_cursors WHERE attempt_id = ?",
	} {
		if _, err := tx.Exec(query, id); err != nil {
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
func recordWorkItem(ex stateWriter, item string) error {
	_, err := ex.Exec(`INSERT INTO work_items VALUES (?, 0) ON CONFLICT(work_item) DO UPDATE SET released = 0`, item)
	if err != nil {
		return fmt.Errorf("record work item %s: %w", item, err)
	}
	return nil
}

// markWorkItemReleased sets the mark on a recorded row. It never inserts, so an
// item the runner does not hold is ignored, and repeating it changes nothing.
func markWorkItemReleased(ex stateWriter, item string) error {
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
// has removed its directories and cache. It deletes only a row that is still
// released, so a lease that arrived after the pass read the mark keeps its row.
// Repeating it deletes nothing more.
func (r *Runner) forgetWorkItem(item string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.forgetWorkItemLocked(item)
}

// forgetWorkItemLocked releases the item's environment uses in the same commit.
func (r *Runner) forgetWorkItemLocked(item string) error {
	// Deliberate duplication: recordRoundFiles, forgetAttempt and takeInLeases
	// own their transactions. Share the wrapper if they need a common policy.
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.Exec("DELETE FROM work_items WHERE work_item = ? AND released = 1", item)
	if err != nil {
		return err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if deleted != 0 {
		if _, err := tx.Exec("DELETE FROM environment_uses WHERE work_item = ?", item); err != nil {
			return err
		}
	}
	return tx.Commit()
}
