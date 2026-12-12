// Package runner pulls leases and executes their model steps through the agent layer.
package runner

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	syncInterval   = 5 * time.Second
	maxBackoff     = time.Minute
	attemptTimeout = time.Minute
)

// Config supplies the API client, local capacity and signed-in harnesses.
type Config struct {
	Client    apiv1.APIClient
	Token     string
	Build     string
	Labels    []string
	Slots     map[string]int
	Harnesses map[string]agent.Harness
	Agent     *agent.Config
	Root      string
	Remote    string
	Limits    UnitLimits
	UsageStep float64
	// Sandbox names the tools of the runner's pinned closure. The runner
	// executes attempts only when all three are set.
	Sandbox sandbox.Tools
}

// Runner supervises leased attempts and persists their state across restarts.
type Runner struct {
	cfg          Config
	layout       diskLayout
	db           *sql.DB
	units        units
	poll         time.Duration
	failures     chan error
	runtimeLimit time.Duration
	nix          nixCommand

	mu           sync.Mutex
	nixReady     bool
	nixSystem    string
	realising    map[string]chan struct{}
	attempts     map[string]*attempt
	waiting      []*attempt
	arrivals     uint64
	held         map[string]int
	running      sync.WaitGroup
	resultOffset int
	probing      map[string]bool
	readings     []*apiv1.PlanUsageReading
}

type attempt struct {
	lease                    *apiv1.Lease
	timeLeft                 time.Duration
	phase                    phase
	stopRequested            bool
	eventsTotal, eventsAcked int64
	logTotal, logAcked       int64
	usageLatest              *apiv1.UsageSnapshot
	usageHeld                int64
	pending                  []*apiv1.AttemptEvent
	result                   *apiv1.AttemptResult
	// resultDeferred marks a result the last sync left out for size. The
	// upload pass sends it. resultUploaded stops later passes resending it.
	// Neither is persisted: a restart repeats the upload once, which is a no-op.
	resultDeferred, resultUploaded bool

	// arrival orders waiting attempts that share a place in the work order. It
	// is kept in memory: after a restart the attempts queue in id order.
	arrival uint64

	// Preparation is kept in memory. After a restart, a waiting attempt
	// prepares again using the evaluation cache.
	preparing bool
	prepared  *prepared
}

// New loads held leases from Root. Execution capacity requires all three
// sandbox tools.
func New(cfg Config) (*Runner, error) {
	if cfg.Root == "" {
		return nil, errors.New("runner root is required")
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, err
	}
	cfg.Labels = append(slices.Clone(cfg.Labels), slices.Collect(maps.Keys(cfg.Harnesses))...)
	slices.Sort(cfg.Labels)
	cfg.Labels = slices.Compact(cfg.Labels)
	cfg.Slots = maps.Clone(cfg.Slots)
	cfg.Harnesses = maps.Clone(cfg.Harnesses)
	cfg.Limits.CPUQuota = cmp.Or(cfg.Limits.CPUQuota, "400%")
	cfg.Limits.MemoryMax = cmp.Or(cfg.Limits.MemoryMax, "16G")
	cfg.Limits.TasksMax = cmp.Or(cfg.Limits.TasksMax, 8192)
	if cfg.UsageStep <= 0 {
		cfg.UsageStep = 0.50
	}
	r := &Runner{
		cfg: cfg, layout: diskLayout{root: root}, runtimeLimit: attemptTimeout, poll: time.Second,
		nix: execNix, realising: make(map[string]chan struct{}), probing: make(map[string]bool),
		attempts: make(map[string]*attempt), held: make(map[string]int), failures: make(chan error, 1),
	}
	if cfg.Sandbox.Bwrap != "" && cfg.Sandbox.Pasta != "" && cfg.Sandbox.CABundle != "" {
		r.units = systemdUnits{}
	}
	r.db, err = openState(r.layout.stateDB())
	if err != nil {
		return nil, fmt.Errorf("open runner state: %w", err)
	}
	if err := r.loadAttempts(); err != nil {
		_ = r.db.Close()
		return nil, fmt.Errorf("load runner attempts: %w", err)
	}
	return r, nil
}

// Run adopts existing units and syncs until ctx is cancelled. It waits for
// watchers and closes the local state database when the sync loop exits.
func (r *Runner) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		r.running.Wait()
		_ = r.db.Close()
	}()
	if r.units != nil {
		if err := sandbox.WriteEtc(r.layout.etcDir()); err != nil {
			return err
		}
		r.checkNix(ctx)
	}
	if err := r.adopt(ctx); err != nil {
		return err
	}

	backoff := syncInterval
	for ctx.Err() == nil {
		delay := syncInterval
		if err := r.sync(ctx); err != nil {
			if _, remote := status.FromError(err); !remote {
				return err
			}
			delay = jitter(backoff)
			backoff = min(backoff*2, maxBackoff)
		} else {
			backoff = syncInterval
			// A failed upload leaves its cursor eligible for the next pass.
			_ = r.upload(ctx)
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-r.failures:
			return err
		case <-time.After(delay):
		}
	}
	return nil
}

// apiContext applies the unary deadline and the runner's credential to a call.
func (r *Runner) apiContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return apitransport.CallContext(ctx, r.cfg.Token, true)
}

func (r *Runner) sync(ctx context.Context) error {
	call, cancel := r.apiContext(ctx)
	defer cancel()
	req := r.request()
	response, err := r.cfg.Client.Sync(call, req)
	if err != nil {
		return err
	}
	// A probe can finish during the RPC. Retire only the readings sent in it.
	r.mu.Lock()
	clear(r.readings[:len(req.PlanUsage)])
	r.readings = r.readings[len(req.PlanUsage):]
	r.mu.Unlock()
	return r.receive(ctx, response)
}

func (r *Runner) request() *apiv1.SyncRequest {
	r.mu.Lock()
	defer r.mu.Unlock()

	free := make(map[string]int, len(r.cfg.Slots))
	for slot, total := range r.cfg.Slots {
		free[slot] = 0
		if r.units != nil && r.nixReady && r.cfg.Slots["build"] > 0 {
			free[slot] = total - r.held[slot]
		}
	}
	req := &apiv1.SyncRequest{Build: r.cfg.Build, Labels: r.cfg.Labels}
	for _, a := range r.waiting {
		if a.phase != waiting {
			continue
		}
		for slot, count := range a.lease.GetSlots() {
			free[slot] = max(0, free[slot]-int(count))
		}
		req.BuildQueued = req.BuildQueued || a.prepared == nil && !a.preparing || a.lease.GetSlots()["build"] > 0
	}
	req.FreeSlots = make(map[string]int32, len(free))
	for slot, count := range free {
		req.FreeSlots[slot] = int32(min(max(0, count), math.MaxInt32))
	}
	for _, id := range slices.Sorted(maps.Keys(r.attempts)) {
		a := r.attempts[id]
		req.Attempts = append(req.Attempts, &apiv1.AttemptReport{
			AttemptId: id, Generation: a.lease.GetGeneration(),
		})
	}
	// A failed read sends no list; the next sync repeats it.
	if items, err := r.heldWorkItems(); err == nil {
		req.WorkItems = items
	}
	remaining := apitransport.MaxMessageSize - proto.Size(req)
	for _, reading := range r.readings {
		remaining -= proto.Size(&apiv1.SyncRequest{PlanUsage: []*apiv1.PlanUsageReading{reading}})
		if remaining < 0 {
			break
		}
		req.PlanUsage = append(req.PlanUsage, reading)
	}
	r.addResults(req)
	return req
}

// Running and ended leases both get an identity report first. Results share
// the remaining space and rotate so an unacknowledged result cannot monopolize
// it. A result that needs more space is marked deferred and goes by upload.
func (r *Runner) addResults(req *apiv1.SyncRequest) {
	var pending []*apiv1.AttemptReport
	for _, report := range req.Attempts {
		if a := r.attempts[report.AttemptId]; r.resultReady(a) && !a.resultUploaded {
			pending = append(pending, report)
		}
	}
	if len(pending) == 0 {
		return
	}
	remaining := apitransport.MaxMessageSize - proto.Size(req)
	start := r.resultOffset % len(pending)
	r.resultOffset = (start + 1) % len(pending)
	for i := range pending {
		report := pending[(start+i)%len(pending)]
		wrapped := &apiv1.SyncRequest{Attempts: []*apiv1.AttemptReport{report}}
		base := proto.Size(wrapped)
		a := r.attempts[report.AttemptId]
		report.Result = a.result
		extra := proto.Size(wrapped) - base
		if extra > remaining {
			report.Result = nil
			a.resultDeferred = true
		} else {
			remaining -= extra
			a.resultDeferred = false
		}
	}
}

// resultReady reports whether the attempt's result may leave the runner: its
// events, log and round files have been acknowledged first, because a result
// can settle the attempt and the acknowledgement then deletes whatever is
// unsent. It runs with mu held.
func (r *Runner) resultReady(a *attempt) bool {
	if a.phase != ended || a.result == nil || a.eventsAcked != a.eventsTotal || a.logAcked != a.logTotal {
		return false
	}
	var unsent int
	err := r.db.QueryRow("SELECT count(*) FROM round_files WHERE attempt_id = ?", a.lease.GetAttemptId()).Scan(&unsent)
	return err == nil && unsent == 0
}

func (r *Runner) receive(ctx context.Context, response *apiv1.SyncResponse) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, pool := range response.GetReadPlanUsage() {
		r.startProbe(ctx, pool)
	}

	granted, err := r.takeInLeases(response)
	if err != nil {
		return err
	}
	for _, a := range granted {
		r.attempts[a.lease.GetAttemptId()] = a
		r.enqueue(a)
	}
	for _, renewal := range response.GetRenewed() {
		if a := r.attempts[renewal.GetAttemptId()]; a != nil {
			a.timeLeft = time.Duration(renewal.GetTimeLeftMillis()) * time.Millisecond
			// The refreshed place is kept in memory; a stored lease holds the
			// place it was granted with until the next sync.
			a.lease.WorkOrder = renewal.GetWorkOrder()
		}
	}
	for id, sequence := range response.GetUsageSequence() {
		if a := r.attempts[id]; a != nil && sequence != a.usageHeld {
			a.usageHeld = sequence
			if err := r.saveAttempt(a); err != nil {
				return err
			}
		}
	}
	for _, id := range response.GetStop() {
		if err := r.stop(ctx, id); err != nil {
			return err
		}
	}
	for _, id := range response.GetAcknowledged() {
		if err := r.stop(ctx, id); err != nil {
			return err
		}
		// Repeating an acknowledgement deletes no additional rows.
		if err := r.forgetAttempt(id); err != nil {
			return err
		}
		delete(r.attempts, id)
	}
	return r.startWaiting(ctx)
}

// takeInLeases records the answer's releases and new leases in one transaction
// and returns the new attempts; memory changes only after it commits, and before
// startWaiting creates any work directory. Releases run first, so a lease for
// the same item in the answer clears the mark. A repeat finds the attempt held
// and the work item's row present, so it writes nothing new. It runs with mu held.
func (r *Runner) takeInLeases(response *apiv1.SyncResponse) ([]*attempt, error) {
	var granted []*attempt
	seen := make(map[string]bool)
	for _, lease := range response.GetGranted() {
		id := lease.GetAttemptId()
		if r.attempts[id] == nil && !seen[id] {
			seen[id] = true
			granted = append(granted, &attempt{lease: lease, phase: waiting, timeLeft: time.Duration(lease.GetTimeLeftMillis()) * time.Millisecond})
		}
	}
	if len(granted) == 0 && len(response.GetReleased()) == 0 {
		return nil, nil
	}
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, item := range response.GetReleased() {
		if err := markWorkItemReleased(tx, item); err != nil {
			return nil, err
		}
	}
	for _, a := range granted {
		if err := saveAttemptTo(tx, a); err != nil {
			return nil, err
		}
		// An item that fails pathComponent never gets a directory.
		if item := a.lease.GetWorkItem(); pathComponent(item) {
			if err := recordWorkItem(tx, item); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return granted, nil
}

func (r *Runner) stop(ctx context.Context, id string) error {
	a := r.attempts[id]
	if a == nil || a.phase == ended {
		return nil
	}
	if a.phase == waiting {
		return r.finishAttempt(a, measures.OutcomeStopped)
	}
	if a.stopRequested {
		return nil
	}
	if r.units == nil {
		return fmt.Errorf("cannot stop attempt %s without a supervisor", id)
	}
	a.stopRequested = true
	if err := r.saveAttempt(a); err != nil {
		return err
	}
	// The persisted stop is repeated on adoption. Stopping an absent unit is a no-op.
	return r.units.stop(ctx, unitPrefix+id)
}

// enqueue runs with mu held. It adds a granted or reloaded lease to the
// waiting attempts and notes its place in line among those that tie.
func (r *Runner) enqueue(a *attempt) {
	r.arrivals++
	a.arrival = r.arrivals
	r.waiting = append(r.waiting, a)
}

// startWaiting runs with mu held. An attempt first prepares its environment
// while holding one build slot and nothing else, then waits for the slots of
// its unit and reserves all of them until the unit has exited.
//
// Waiting attempts are considered by their work item's place in the work
// order, a lease without a place last, then by arrival. A step that cannot
// start claims the kinds of slot it needs, and no lower-ranked step is given a
// slot of a claimed kind, so a step that needs several slots is not starved
// by steps that need one. An attempt that is preparing already holds its slot
// and claims nothing.
func (r *Runner) startWaiting(ctx context.Context) error {
	if ctx.Err() != nil {
		return nil
	}
	slices.SortStableFunc(r.waiting, func(a, b *attempt) int {
		pa, pb := a.lease.GetWorkOrder(), b.lease.GetWorkOrder()
		if (pa == 0) != (pb == 0) {
			if pa == 0 {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(pa, pb), cmp.Compare(a.arrival, b.arrival))
	})
	claimed := make(map[string]bool)
	queued := r.waiting[:0]
	for _, a := range r.waiting {
		if a.phase != waiting {
			continue
		}
		if r.units == nil {
			if err := r.finishAttempt(a, measures.OutcomeFailed); err != nil {
				return err
			}
			continue
		}
		if a.prepared == nil {
			if r.cfg.Slots["build"] < 1 {
				// No amount of waiting gives this runner a build slot.
				if err := r.finishAttempt(a, measures.OutcomeFailed); err != nil {
					return err
				}
				continue
			}
			queued = append(queued, a)
			if a.preparing {
				continue
			}
			if !claimed["build"] && r.nixReady && r.fits(map[string]int32{"build": 1}) {
				r.prepare(ctx, a)
			} else {
				claimed["build"] = true
			}
			continue
		}
		slots := a.lease.GetSlots()
		if r.fits(slots) && !anyClaimed(claimed, slots) {
			if err := r.startAttempt(ctx, a); err != nil {
				return err
			}
			continue
		}
		for slot, count := range slots {
			claimed[slot] = claimed[slot] || count > 0
		}
		queued = append(queued, a)
	}
	clear(r.waiting[len(queued):])
	r.waiting = queued
	return nil
}

// anyClaimed counts only the kinds a step needs; a zero entry needs nothing.
func anyClaimed(claimed map[string]bool, slots map[string]int32) bool {
	for slot, count := range slots {
		if count > 0 && claimed[slot] {
			return true
		}
	}
	return false
}

func (r *Runner) reserve(a *attempt, direction int) {
	for slot, count := range a.lease.GetSlots() {
		r.held[slot] += direction * int(count)
	}
}

func (r *Runner) fits(slots map[string]int32) bool {
	for slot, count := range slots {
		if int(count) > r.cfg.Slots[slot]-r.held[slot] {
			return false
		}
	}
	return true
}

// jitter spreads a delay over its upper half so that repeated callers do not
// retry in step.
func jitter(d time.Duration) time.Duration {
	return d/2 + rand.N(d/2)
}
