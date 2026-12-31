package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/target"
)

const (
	worldUp          = "journeys.up"
	worldClean       = "clean"
	defaultWorldHold = 2 * time.Hour
)

type worldRecord struct {
	id, attempt, shell, cacheVariable string
	released                          bool
	output, cleanArgv                 []byte
	cleanMillis, commandMillis        int64
	kept                              bool
	develop                           bool
	workItem, bound                   string
	deadline                          time.Time
	vm                                int
}

func (w worldRecord) environmentOwner() string { return "vm/" + w.id }

func (w worldRecord) allowlist() (target.UpOutput, error) {
	return target.ParseUpOutput(w.output)
}

type worldCommand struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (r *Runner) lockWorlds(ctx context.Context) (func(), error) {
	select {
	case r.worldGate <- struct{}{}:
		unlock := func() { <-r.worldGate }
		if err := ctx.Err(); err != nil {
			unlock()
			return nil, err
		}
		return unlock, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

const selectWorlds = `SELECT id, worlds.attempt_id, released, up_output, clean_argv,
	clean_timeout_millis, shell, cache_variable, command_timeout_millis,
	kept_worlds.world_id IS NOT NULL, COALESCE(work_item, ''), COALESCE(deadline_millis, 0),
	COALESCE(kept_worlds.vm_slots, development_worlds.vm_slots, journey_worlds.vm_slots, 0),
	COALESCE(bound_attempt, ''), development_worlds.world_id IS NOT NULL
	FROM worlds LEFT JOIN kept_worlds ON kept_worlds.world_id = id
	LEFT JOIN development_worlds ON development_worlds.world_id = id
	LEFT JOIN journey_worlds ON journey_worlds.world_id = id`

func (w *worldRecord) scan(row interface{ Scan(...any) error }) error {
	var deadline int64
	if err := row.Scan(&w.id, &w.attempt, &w.released, &w.output, &w.cleanArgv,
		&w.cleanMillis, &w.shell, &w.cacheVariable, &w.commandMillis,
		&w.kept, &w.workItem, &deadline, &w.vm, &w.bound, &w.develop); err != nil {
		return err
	}
	if w.kept {
		w.deadline = time.UnixMilli(deadline)
	}
	return nil
}

func (r *Runner) loadWorld(ctx context.Context, id string) (worldRecord, error) {
	var w worldRecord
	err := w.scan(r.db.QueryRowContext(ctx, selectWorlds+" WHERE id = ?", id))
	return w, err
}

func (r *Runner) loadWorlds(ctx context.Context) ([]worldRecord, error) {
	rows, err := r.db.QueryContext(ctx, selectWorlds+" ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var worlds []worldRecord
	for rows.Next() {
		var w worldRecord
		if err := w.scan(rows); err != nil {
			return nil, err
		}
		worlds = append(worlds, w)
	}
	return worlds, rows.Err()
}

// worldLive runs with mu held. The record protects an up in progress as well
// as a world whose output the caller already has.
func (r *Runner) worldLive(w worldRecord, now time.Time) bool {
	if w.released {
		return false
	}
	if w.develop {
		a := r.attempts[w.attempt]
		return a != nil && a.clock != nil && !a.stopRequested
	}
	if w.kept {
		return !w.holdPassed(now) && (w.bound == "" || r.attempts[w.bound] != nil)
	}
	return r.attempts[w.attempt] != nil
}

func (w worldRecord) holdPassed(now time.Time) bool {
	return w.kept && !now.Before(w.deadline)
}

var errWorldHoldPassed = errors.New("its hold passed")

func (w worldRecord) holdError() error {
	return fmt.Errorf("world %s is gone: %w", w.id, errWorldHoldPassed)
}

func (w worldRecord) holder() string {
	if w.bound != "" {
		return w.bound
	}
	return w.attempt
}

func (r *Runner) keepWorld(ctx context.Context, id string) error {
	unlock, err := r.lockWorlds(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	w, err := r.loadWorld(ctx, id)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.attempts[w.attempt]
	if w.released || w.output == nil || a == nil {
		return fmt.Errorf("world %s is not ready to keep", id)
	}
	// Read the original reservation on a repeat, including after a failed reply.
	if w.kept {
		r.worldVM[id] = worldSlots{start: w.attempt, vm: w.vm}
		return nil
	}
	// Leases written before the hold field use the default.
	hold := millis(a.lease.GetWorldHoldMillis())
	if hold == 0 {
		hold = defaultWorldHold
	}
	// Deliberate duplication: startWorld also takes a journey world's VM count
	// from the lease. A world registered without a journey_worlds row has no
	// stored count. Use w.vm here once no runner can hold such a world.
	vm := int(a.lease.GetSlots()["vm"])
	// The world ID detects a repeat and preserves its original deadline and slots.
	if _, err := r.db.ExecContext(ctx, `INSERT INTO kept_worlds (world_id, work_item, deadline_millis, vm_slots)
		VALUES (?, ?, ?, ?) ON CONFLICT(world_id) DO NOTHING`,
		id, a.lease.GetWorkItem(), time.Now().Add(hold).UnixMilli(), vm); err != nil {
		return err
	}
	r.worldVM[id] = worldSlots{start: w.attempt, vm: vm}
	return nil
}

// handWorld binds the world before the next attempt prepares its sandbox.
func (r *Runner) handWorld(ctx context.Context, id, attempt string) error {
	unlock, err := r.lockWorlds(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	w, err := r.loadWorld(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("world %s is gone", id)
	}
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if w.holdPassed(now) {
		return w.holdError()
	}
	if !w.kept || !r.worldLive(w, now) {
		return fmt.Errorf("world %s is not live and kept", id)
	}
	a := r.attempts[attempt]
	if a == nil || attempt == w.attempt || a.lease.GetWorkItem() != w.workItem {
		return fmt.Errorf("world %s requires a second held attempt of work item %s", id, w.workItem)
	}
	// The stored binding makes a repeat a no-op and rules out reassignment.
	if w.bound == attempt {
		return nil
	}
	if w.bound != "" {
		return fmt.Errorf("world %s is already bound to attempt %s", id, w.bound)
	}
	_, err = r.db.ExecContext(ctx, "UPDATE kept_worlds SET bound_attempt = ? WHERE world_id = ?", attempt, id)
	return err
}

func (r *Runner) startWorld(ctx context.Context, lease *apiv1.Lease, input target.UpInput) (target.UpOutput, error) {
	if r.units == nil {
		return target.UpOutput{}, errors.New("cannot start a world without a supervisor")
	}
	if err := validateCommandIdentity(lease.GetAttemptId(), lease.GetWorkItem()); err != nil {
		return target.UpOutput{}, err
	}
	if !attemptIDPattern.MatchString(input.ID) {
		return target.UpOutput{}, fmt.Errorf("invalid world identifier %q", input.ID)
	}
	input.StateDir = r.layout.worldDir(input.ID)
	if err := input.Validate(); err != nil {
		return target.UpOutput{}, err
	}
	up, clean := lease.GetJourneyUp().GetArgs(), lease.GetJourneyClean().GetArgs()
	if len(up) == 0 || len(clean) == 0 || lease.GetJourneyTimeoutMillis() <= 0 || lease.GetCommandTimeoutMillis() <= 0 {
		return target.UpOutput{}, errors.New("the lease must carry journeys.up, journeys.clean and their timeouts")
	}
	cleanArgv, err := json.Marshal(clean)
	if err != nil {
		return target.UpOutput{}, err
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return target.UpOutput{}, err
	}
	w := worldRecord{
		id:            input.ID,
		attempt:       lease.GetAttemptId(),
		cleanArgv:     cleanArgv,
		develop:       input.Purpose == target.PurposeDevelop,
		vm:            input.Setup.Nodes,
		shell:         lease.GetEnvironment().GetShell(),
		cacheVariable: lease.GetEnvironment().GetCacheVariable(),
		cleanMillis:   lease.GetJourneyTimeoutMillis(),
		commandMillis: lease.GetCommandTimeoutMillis(),
	}
	if !w.develop {
		// Deliberate duplication: keepWorld reads the same count from the lease
		// for worlds without a journey_worlds row. Join them once no runner can
		// hold such a world, and change both if the count's source changes.
		w.vm = int(lease.GetSlots()["vm"])
	}
	call, done, err := r.registerWorld(ctx, w)
	if err != nil {
		return target.UpOutput{}, err
	}
	out, err := r.bringWorldUp(call, w, up, payload, r.layout.reportsDir(lease.GetWorkItem(), w.attempt))
	if err != nil {
		// Persist release before letting a waiting teardown proceed, even if
		// the caller cancelled. The next reconcile can then finish it.
		markErr := r.markWorldReleased(ctx, w.id)
		done()
		return target.UpOutput{}, errors.Join(err, markErr, r.finishWorldRelease(ctx, w.id))
	}
	done()
	return out, nil
}

func (r *Runner) registerWorld(ctx context.Context, w worldRecord) (context.Context, func(), error) {
	unlock, err := r.lockWorlds(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	old, err := r.loadWorld(ctx, w.id)
	switch {
	case err == nil:
		r.mu.Lock()
		live := r.worldLive(old, time.Now())
		r.mu.Unlock()
		if live {
			return nil, nil, fmt.Errorf("world %s is already live", w.id)
		}
		if err := r.tearDownWorld(ctx, old); err != nil {
			return nil, nil, err
		}
	case errors.Is(err, sql.ErrNoRows):
		if err := r.removeWorldFiles(ctx, w.id); err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.attempts[w.attempt] == nil || w.develop && !r.worldLive(w, time.Now()) {
		return nil, nil, fmt.Errorf("world %s has no held attempt %s", w.id, w.attempt)
	}
	// The world ID detects a repeat before creating any world files or units.
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO worlds
		(id, attempt_id, clean_argv, clean_timeout_millis, shell, cache_variable, command_timeout_millis)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, w.id, w.attempt, w.cleanArgv, w.cleanMillis, w.shell, w.cacheVariable, w.commandMillis); err != nil {
		return nil, nil, err
	}
	if w.develop {
		if _, err := tx.ExecContext(ctx, "INSERT INTO development_worlds VALUES (?, ?, ?)", w.id, w.attempt, w.vm); err != nil {
			return nil, nil, err
		}
	} else if _, err := tx.ExecContext(ctx, "INSERT INTO journey_worlds (world_id, vm_slots) VALUES (?, ?)", w.id, w.vm); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	if !w.develop {
		r.worldVM[w.id] = worldSlots{start: w.attempt, vm: w.vm}
	}
	call, done := r.beginWorldCommand(ctx, vmPrefix+w.id)
	return call, done, nil
}

func (r *Runner) bringWorldUp(ctx context.Context, w worldRecord, argv []string, input []byte, streams string) (target.UpOutput, error) {
	spec, release, err := r.worldUnit(ctx, w, vmPrefix+w.id, worldUp+"-"+w.id, argv, input, streams, millis(w.cleanMillis), true)
	if err != nil {
		return target.UpOutput{}, fmt.Errorf("%s: %w", worldUp, err)
	}
	defer release()
	var state unitState
	if w.develop {
		state, err = r.runCommand(ctx, spec)
	} else {
		state, err = r.runRecordedCommand(ctx, w.attempt, worldUp, spec)
	}
	if err := worldCommandError(worldUp, spec, state, err); err != nil {
		return target.UpOutput{}, err
	}
	w.output, err = os.ReadFile(spec.Stdout)
	if err != nil {
		return target.UpOutput{}, err
	}
	out, err := w.allowlist()
	if err != nil {
		return target.UpOutput{}, fmt.Errorf("%w, stderr: %q", err, commandLogTail(spec.Stderr))
	}
	// An adopted record with bytes has already passed validation. Keep the
	// exact document, including an empty docs array.
	_, err = r.db.ExecContext(ctx, "UPDATE worlds SET up_output = ? WHERE id = ?", w.output, w.id)
	return out, err
}

// beginWorldCommand runs with the world gate and mu held. Completion needs
// only mu, so teardown can cancel and wait for a command while holding the gate.
func (r *Runner) beginWorldCommand(ctx context.Context, name string) (context.Context, func()) {
	call, cancel := context.WithCancel(ctx)
	op := worldCommand{cancel: cancel, done: make(chan struct{})}
	r.worldCommands[name] = op
	return call, func() {
		cancel()
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.worldCommands, name)
		close(op.done)
	}
}

var errWorldsBusy = errors.New("other worlds' cleanup held the runner past the call's reply wait. The command did not run and can be retried")

func (r *Runner) runWorldCommand(ctx context.Context, id, owner, call string, argv []string, input []byte, streams string, timeout time.Duration, gateBy time.Time) (unitState, unitSpec, error) {
	if r.units == nil {
		return unitState{}, unitSpec{}, errors.New("cannot run a world command without a supervisor")
	}
	if !attemptIDPattern.MatchString(id) || !attemptIDPattern.MatchString(call) || call == worldClean || timeout <= 0 {
		return unitState{}, unitSpec{}, fmt.Errorf("invalid world command %q for %q or its timeout", call, id)
	}
	gateCtx, cancel := context.WithDeadline(ctx, gateBy)
	unlock, err := r.lockWorlds(gateCtx)
	cancel()
	if err != nil {
		if err := ctx.Err(); err != nil {
			return unitState{}, unitSpec{}, err
		}
		return unitState{}, unitSpec{}, errWorldsBusy
	}
	w, err := r.loadWorld(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		err = errNoCallerWorld
	}
	if err != nil {
		unlock()
		return unitState{}, unitSpec{}, err
	}
	name := vmPrefix + id + "." + call
	r.mu.Lock()
	var done func()
	// An identifier may have been released and reused since the caller
	// selected it. Check the owner under the gate before starting a unit.
	now := time.Now()
	switch {
	case w.holder() != owner:
		err = errNoCallerWorld
	case w.holdPassed(now):
		err = w.holdError()
	case !r.worldLive(w, now) || w.output == nil:
		err = fmt.Errorf("world %s is not ready for commands", id)
	case r.worldCommands[name].done != nil:
		err = fmt.Errorf("world %s is already running command %s", id, call)
	default:
		ctx, done = r.beginWorldCommand(ctx, name)
	}
	r.mu.Unlock()
	unlock()
	if err != nil {
		return unitState{}, unitSpec{}, err
	}
	defer done()
	return r.runWorldUnit(ctx, w, call, argv, input, streams, timeout)
}

func (r *Runner) runWorldUnit(ctx context.Context, w worldRecord, call string, argv []string, input []byte, streams string, timeout time.Duration) (unitState, unitSpec, error) {
	spec, release, err := r.worldUnit(ctx, w, vmPrefix+w.id+"."+call, call, argv, input, streams, timeout, false)
	if err != nil {
		return unitState{}, unitSpec{}, err
	}
	defer release()
	state, err := r.runCommand(ctx, spec)
	var stop *commandStopError
	if !errors.As(err, &stop) {
		r.layout.cleanup(r.layout.hostRuntime(spec.Name))
	}
	return state, spec, worldCommandError(call, spec, state, err)
}

func (r *Runner) worldUnit(ctx context.Context, w worldRecord, name, op string, argv []string, input []byte, streams string, timeout time.Duration, remain bool) (unitSpec, func(), error) {
	if err := releaseHostUnit(ctx, r.units, &r.layout, name); err != nil {
		return unitSpec{}, nil, err
	}
	prepare, cancel := context.WithTimeout(ctx, millis(w.commandMillis))
	defer cancel()
	head, release, err := r.layout.useTrustedMain(prepare)
	if err != nil {
		return unitSpec{}, nil, err
	}
	spec, err := r.worldUnitAt(prepare, w, head, name, op, argv, input, streams, timeout, remain)
	if err != nil {
		release()
		return unitSpec{}, nil, err
	}
	return spec, release, nil
}

func (r *Runner) worldUnitAt(ctx context.Context, w worldRecord, head, name, op string, argv []string, input []byte, streams string, timeout time.Duration, remain bool) (unitSpec, error) {
	tree, err := r.commitTree(ctx, head)
	if err != nil {
		return unitSpec{}, err
	}
	// Work item identifiers cannot contain a slash. This use belongs only
	// to the world and is deleted in the same transaction as its record.
	env, err := r.realiseEnvironment(ctx, w.environmentOwner(), tree, w.shell, millis(w.commandMillis), true)
	if err != nil {
		return unitSpec{}, err
	}
	dir := r.layout.worldDir(w.id)
	cache := r.layout.sharedCache(env.ID)
	if cache == "" {
		cache = filepath.Join(dir, "cache")
	}
	// A retry uses the same cache directory.
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return unitSpec{}, err
	}
	spec := unitSpec{Name: name, Slice: vmSlice, Dir: r.layout.trustedMain(), Runtime: timeout, Remain: remain}
	if err := spec.writeStreams(streams, op, input); err != nil {
		return unitSpec{}, err
	}
	return r.hostCommandUnit(spec, argv, env, filepath.Join(dir, "home"), cache, w.cacheVariable)
}

func worldCommandError(op string, spec unitSpec, state unitState, err error) error {
	switch {
	case err != nil:
		return fmt.Errorf("%s: %w, stderr: %q", op, err, commandLogTail(spec.Stderr))
	case state.TimedOut:
		return fmt.Errorf("%s timed out after %s, stderr: %q", op, spec.Runtime, commandLogTail(spec.Stderr))
	case state.Failed || state.ExitStatus != 0:
		return fmt.Errorf("%s failed with status %d, stderr: %q", op, state.ExitStatus, commandLogTail(spec.Stderr))
	default:
		return nil
	}
}

func (r *Runner) releaseWorld(ctx context.Context, id string) error {
	if err := r.markWorldReleased(ctx, id); err != nil {
		return err
	}
	return r.finishWorldRelease(ctx, id)
}

func (r *Runner) markWorldReleased(ctx context.Context, id string) error {
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), hostManagerTimeout)
	defer cancel()
	// A repeated release changes no row once the mark is set or the row is gone.
	_, err := r.db.ExecContext(write, "UPDATE worlds SET released = 1 WHERE id = ? AND released = 0", id)
	return err
}

func (r *Runner) finishWorldRelease(ctx context.Context, id string) error {
	unlock, err := r.lockWorlds(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	w, err := r.loadWorld(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || !w.released {
		return err
	}
	if r.units == nil {
		return errors.New("cannot tear down a world without a supervisor")
	}
	return r.tearDownWorld(ctx, w)
}

// tearDownWorld runs under the gate. clean receives a snapshot of live IDs
// taken while new records and commands are excluded. Its input makes retries
// safe after either a failed clean or an interruption in the remaining steps.
func (r *Runner) tearDownWorld(ctx context.Context, w worldRecord) error {
	worlds, err := r.loadWorlds(ctx)
	if err != nil {
		return err
	}
	live := make([]string, 0, len(worlds))
	var interrupted []string
	var quiesce []worldCommand
	r.mu.Lock()
	now := time.Now()
	for _, record := range worlds {
		if r.worldLive(record, now) {
			live = append(live, record.id)
		} else if record.output == nil {
			interrupted = append(interrupted, record.id)
		}
	}
	for name, op := range r.worldCommands {
		if !slices.Contains(live, worldUnitID(name)) {
			quiesce = append(quiesce, op)
		}
	}
	r.mu.Unlock()
	for _, op := range quiesce {
		op.cancel()
	}
	for _, op := range quiesce {
		select {
		case <-op.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// Clean acts on every non-live world. Stop interrupted ups first so
	// they cannot create resources during or after this sweep.
	for _, id := range interrupted {
		if err := r.stopWorldUnits(ctx, id); err != nil {
			return err
		}
	}
	var argv []string
	if err := json.Unmarshal(w.cleanArgv, &argv); err != nil {
		return err
	}
	input, err := json.Marshal(struct {
		Live []string `json:"live"`
	}{Live: live})
	if err != nil {
		return err
	}
	if _, _, err := r.runWorldUnit(ctx, w, worldClean, argv, input, filepath.Join(r.layout.worldDir(w.id), "units"), millis(w.cleanMillis)); err != nil {
		return err
	}
	if err := r.removeWorldFiles(ctx, w.id); err != nil {
		return err
	}
	// Once the directory is absent, dropping the row and its uses is atomic.
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "DELETE FROM environment_uses WHERE work_item = ?", w.environmentOwner()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM worlds WHERE id = ?", w.id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM kept_worlds WHERE world_id = ?", w.id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM development_worlds WHERE world_id = ?", w.id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM journey_worlds WHERE world_id = ?", w.id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.mu.Lock()
	if dev := r.developVM[w.id]; dev != nil {
		dev.cleaned = true
		r.forgetCleanedDevelopmentWorld(w.id, dev)
	}
	delete(r.worldVM, w.id)
	r.mu.Unlock()
	return nil
}

func worldUnitID(name string) string {
	id, _, _ := strings.Cut(strings.TrimPrefix(name, vmPrefix), ".")
	return id
}

func (r *Runner) removeWorldFiles(ctx context.Context, id string) error {
	if err := r.stopWorldUnits(ctx, id); err != nil {
		return err
	}
	return r.layout.remove(r.layout.worldDir(id))
}

func (r *Runner) stopWorldUnits(ctx context.Context, id string) error {
	names, err := r.worldUnitNames(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		if worldUnitID(name) == id {
			if err := releaseHostUnit(ctx, r.units, &r.layout, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runner) worldUnitNames(ctx context.Context) ([]string, error) {
	names, err := listUnits(ctx, r.units, vmPrefix)
	if err != nil {
		return nil, err
	}
	if r.layout.runtimeRoot != "" {
		entries, err := readOwnerDirectory(r.layout.hostRuntimes())
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), vmPrefix) {
				names = append(names, entry.Name())
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func (r *Runner) adoptWorlds(ctx context.Context) error {
	// A missing document identifies an interrupted up. Development worlds
	// belong to the original turn and never survive a runner restart.
	if _, err := r.db.ExecContext(ctx, "UPDATE worlds SET released = 1 WHERE released = 0 AND (up_output IS NULL OR id IN (SELECT world_id FROM development_worlds))"); err != nil {
		return err
	}
	return retrySweep(ctx, func() error {
		names, err := r.worldUnitNames(ctx)
		if err != nil {
			return err
		}
		for _, name := range names {
			if strings.Contains(name, ".") {
				if err := releaseHostUnit(ctx, r.units, &r.layout, name); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (r *Runner) reconcileWorlds(ctx context.Context) {
	// An opening world may still be building and have no durable world row.
	r.mu.Lock()
	for _, dev := range r.developVM {
		a := r.attempts[dev.attempt]
		if dev.opening && (a == nil || a.clock == nil || a.stopRequested) {
			dev.cancel(errTurnEnded)
		}
	}
	r.mu.Unlock()
	unlock, err := r.lockWorlds(ctx)
	if err != nil {
		return
	}
	defer unlock()
	worlds, err := r.loadWorlds(ctx)
	if err != nil {
		slog.Warn("read world records", "error", err)
		return
	}
	// Observe the units before making any removals. If the manager cannot
	// list them, a later pass will retry with the records still intact.
	names, err := r.worldUnitNames(ctx)
	if err != nil {
		slog.Warn("list world units", "error", err)
		return
	}
	recorded := make(map[string]bool, len(worlds))
	for _, w := range worlds {
		recorded[w.id] = true
		r.mu.Lock()
		live := r.worldLive(w, time.Now())
		r.mu.Unlock()
		if !live {
			if err := r.tearDownWorld(ctx, w); err != nil {
				slog.Warn("tear down world", "world", w.id, "error", err)
			}
		}
	}
	// A failed release before registration cannot leave a durable world.
	// Forget its reservation once the database again confirms that absence.
	r.mu.Lock()
	for id, dev := range r.developVM {
		if !recorded[id] && !dev.opening && !dev.closing && !dev.building {
			delete(r.developVM, id)
		}
	}
	r.mu.Unlock()
	// The record is written first and dropped last, so these orphans need
	// no clean. An unobserved stop leaves its directory for another pass.
	blocked := make(map[string]bool)
	for _, name := range names {
		id := worldUnitID(name)
		if !recorded[id] {
			if err := releaseHostUnit(ctx, r.units, &r.layout, name); err != nil {
				blocked[id] = true
				slog.Warn("release orphan world unit", "unit", name, "error", err)
			}
		}
	}
	entries, err := readOwnerDirectory(r.layout.worldRoot())
	if err != nil {
		slog.Warn("read world directories", "error", err)
		return
	}
	for _, entry := range entries {
		id := entry.Name()
		if recorded[id] || blocked[id] {
			continue
		}
		path := r.layout.worldDir(id)
		r.mu.Lock()
		claimed, err := r.claimDiskOrphan(path, worldOwner)
		r.mu.Unlock()
		if err == nil && claimed {
			err = r.layout.remove(path)
		}
		if err != nil {
			slog.Warn("remove orphan world directory", "path", path, "error", err)
		}
	}
}

func millis(value int64) time.Duration { return time.Duration(value) * time.Millisecond }
