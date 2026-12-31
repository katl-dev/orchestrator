// Package runner pulls leases and executes their model steps through the agent layer.
package runner

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/pathname"
	"github.com/katl-dev/orchestrator/machine"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

const (
	syncInterval = 5 * time.Second
	maxBackoff   = time.Minute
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
	// CacheRoot holds the shared caches by environment identity. Empty means
	// there are none and work items start with empty caches.
	CacheRoot string
	// HostPath supplies host tools to host units and the removal namespace.
	HostPath []string
	// Unshare is the pinned executable for subordinate-ID removal, if enabled.
	Unshare string
	// RuntimeRoot is the runtime directory of the runner's systemd user manager.
	RuntimeRoot string
	// Remote is the target repository's URL, to which attempt refs are pushed.
	Remote    string
	Limits    UnitLimits
	UsageStep float64
	// Sandbox names the tools of the runner's pinned closure. The runner
	// executes attempts only when all three are set.
	Sandbox sandbox.Tools
	// Services are named handlers available to the roles selected by Uses.
	Services map[string]Service
}

// Runner supervises leased attempts and persists their state across restarts.
type Runner struct {
	executable  string
	cfg         Config
	layout      diskLayout
	db          *sql.DB
	runtimeLock *os.File
	units       units
	poll        time.Duration
	failures    chan error
	pushWake    chan struct{}
	// pushProtocols are the git transports a push may use. Production pushes
	// to GitHub over HTTPS only.
	pushProtocols  []string
	loadRole       func(string) (*roles.Template, error)
	nix            nixCommand
	currentUser    func() (*user.User, error)
	observeMachine func(context.Context) machine.Record
	runnerName     string // Authenticated name, used by the sync loop.

	servicesMu   sync.Mutex
	serviceStops map[string]func()
	worldGate    chan struct{} // Acquired before mu, never while holding it.

	mu              sync.Mutex
	runCtx          context.Context
	nixReady        bool
	nixSystem       string
	machineDigest   string
	pendingMachines map[string][]byte
	// Upload uses the capability from the latest sync response.
	acceptsTerminalEvents bool
	// hold is the default-branch environment hold. recheckEvery spaces the
	// rechecks that can clear it.
	hold        *envHold
	rechecking  bool
	nextRecheck time.Time
	// recheckFailures counts probes that failed to reach an answer in a row.
	recheckFailures int
	// target is what the control plane last sent a runner that reported an
	// environment error. A new hold drops it, so a sync supplies it afresh.
	target       *envSettings
	recheckEvery time.Duration
	realising    map[string]chan struct{}
	releasing    map[string]bool
	attempts     map[string]*attempt
	waiting      []*attempt
	arrivals     uint64
	held         map[string]int
	worldVM      map[string]worldSlots
	developVM    map[string]*developmentWorld
	running      sync.WaitGroup
	pushing      sync.WaitGroup // The pusher, which ends only with Run.
	resultOffset int
	probing      map[string]bool
	readings     []*apiv1.PlanUsageReading

	worldCommands map[string]worldCommand

	// Counts are cumulative for this process and reset when it restarts.
	credentialMatches map[string]int64
	diskOrphans       map[string]int64
	diskBytes         map[string]int64

	// The runner token lives here only: never on disk, in git's configuration
	// or in a sandbox.
	pushToken        string
	pushTokenExpires time.Time
	pushTokenStale   bool            // The held token was refused; the next sync asks for another.
	pushDeferred     map[string]bool // Attempts waiting for the next sync after a refusal.
}

type attempt struct {
	lease                    *apiv1.Lease
	reserved                 bool
	timeLeft                 time.Duration
	phase                    phase
	stopRequested            bool
	eventsTotal, eventsAcked int64
	logTotal, logAcked       int64
	usageLatest              *apiv1.UsageSnapshot
	usageHeld                int64
	pending                  []*apiv1.AttemptEvent
	result                   *apiv1.AttemptResult
	signIn                   attemptSignIn
	// resultDeferred marks a result the last sync left out for size. The
	// upload pass sends it. resultUploaded stops later passes resending it.
	// Neither is persisted: a restart repeats the upload once, which is a no-op.
	resultDeferred, resultUploaded bool
	// A restart resends world calls. The control plane acknowledges the held
	// bytes of each call without storing them twice.
	worldCallsHeld bool

	// arrival orders waiting attempts that share a place in the work order. It
	// is kept in memory: after a restart the attempts queue in id order.
	arrival uint64
	// An adopted waiting attempt must release its old service directory
	// before a new listener can use that path.
	serviceRelease <-chan error

	// Preparation is kept in memory. A waiting attempt, including a parked
	// repair, prepares again using the evaluation cache after a restart.
	cancelPrepare  context.CancelFunc
	prepared       *prepared
	readRepair     *parkedRepair
	rebased        string
	firstConflict  *apiv1.RebaseResult
	rebaseConflict *replayConflict
	rebaseHandover *apiv1.RebaseResult

	rebaseTurn      *rebaseTurn // The last rebase model turn, including on adoption.
	rebaseTurns     map[rebaseTurnKey]*rebaseTurn
	turnUsage       map[string]*apiv1.TurnUsage
	delivery        *deliveryJob  // Present only in the process driving the loop.
	turn            *deliveryTurn // Durable inputs for decoding the latest turn.
	clock           *turnClock    // In-memory timing for the current turn.
	adoptedDelivery bool          // The restarted runner can report evidence but cannot continue delivery.
	launchFailed    bool          // Durable failure to start or confirm the latest turn's unit.
	resultWithheld  bool          // The turn's decoded body may be validated locally but never reported.

	requests        map[int]*requestRun
	activeRequest   *requestRun
	eventSequence   int64
	replayingEvents bool
	deferredEvents  []*apiv1.AttemptEvent
}

type worldSlots struct {
	start string
	vm    int
}

// New locks the configured user runtime directory until Run returns and
// loads held leases from Root. Sandboxed execution requires bwrap, pasta and
// the CA bundle.
func New(cfg Config) (_ *Runner, err error) {
	if cfg.Root == "" {
		return nil, errors.New("runner root is required")
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, err
	}
	if cfg.CacheRoot != "" {
		cfg.CacheRoot, err = filepath.Abs(cfg.CacheRoot)
		if err != nil {
			return nil, err
		}
	}
	cfg.Labels = append(slices.Clone(cfg.Labels), slices.Collect(maps.Keys(cfg.Harnesses))...)
	slices.Sort(cfg.Labels)
	cfg.Labels = slices.Compact(cfg.Labels)
	cfg.Slots = maps.Clone(cfg.Slots)
	cfg.Harnesses = maps.Clone(cfg.Harnesses)
	cfg.Services = maps.Clone(cfg.Services)
	cfg.HostPath = slices.Clone(cfg.HostPath)
	cfg.Limits.CPUQuota = cmp.Or(cfg.Limits.CPUQuota, "400%")
	cfg.Limits.MemoryMax = cmp.Or(cfg.Limits.MemoryMax, "16G")
	cfg.Limits.TasksMax = cmp.Or(cfg.Limits.TasksMax, 8192)
	if cfg.UsageStep <= 0 {
		cfg.UsageStep = 0.50
	}
	var runtimeRoot string
	if cfg.RuntimeRoot != "" {
		runtimeRoot = filepath.Join(cfg.RuntimeRoot, "seter-runner")
	}
	executable, err := os.Executable()
	if err == nil {
		executable, err = filepath.EvalSymlinks(executable)
	}
	if err != nil {
		return nil, fmt.Errorf("find runner executable: %w", err)
	}
	var walk []string
	if cfg.Unshare != "" {
		walk = []string{executable, "remove-tree"}
	}
	r := &Runner{
		cfg:          cfg,
		executable:   executable,
		poll:         time.Second,
		recheckEvery: time.Minute,
		layout: diskLayout{
			root:        root,
			cacheRoot:   cfg.CacheRoot,
			runtimeRoot: runtimeRoot,
			unshare:     cfg.Unshare,
			hostPath:    cfg.HostPath,
			walk:        walk,
			removal:     removalState{wake: make(chan struct{}, 1)},
		},
		loadRole:          roles.Load,
		nix:               execNix,
		currentUser:       user.Current,
		realising:         make(map[string]chan struct{}),
		probing:           make(map[string]bool),
		attempts:          make(map[string]*attempt),
		held:              make(map[string]int),
		failures:          make(chan error, 1),
		pushWake:          make(chan struct{}, 1),
		pushProtocols:     []string{"https"},
		pushDeferred:      make(map[string]bool),
		serviceStops:      make(map[string]func()),
		worldGate:         make(chan struct{}, 1),
		worldCommands:     make(map[string]worldCommand),
		worldVM:           make(map[string]worldSlots),
		developVM:         make(map[string]*developmentWorld),
		credentialMatches: map[string]int64{credentialPush: 0, credentialResult: 0},
		pendingMachines:   make(map[string][]byte),
		releasing:         make(map[string]bool),
		diskOrphans:       map[string]int64{workItemOwner: 0, reviewOwner: 0, worldOwner: 0},
	}
	if r.cfg.Services == nil {
		r.cfg.Services = make(map[string]Service)
	}
	r.cfg.Services[sandboxlayout.WorldCommand] = Service{Uses: servesWorld, Serve: r.serveWorld}
	r.cfg.Services[requestService] = Service{Uses: (*roles.Template).AllowsRequests, Serve: r.serveRequest}
	r.cfg.Services[sandboxlayout.TrackerCommand] = Service{Uses: func(*roles.Template) bool { return true }, Serve: r.serveTracker}
	r.observeMachine = r.readMachine
	if cfg.Sandbox.Bwrap != "" && cfg.Sandbox.Pasta != "" && cfg.Sandbox.CABundle != "" {
		r.units = systemdUnits{}
	}
	if runtimeRoot != "" {
		r.runtimeLock, err = r.layout.acquireRuntimeLock()
		if err != nil {
			return nil, err
		}
		defer func() {
			if err != nil {
				_ = r.runtimeLock.Close()
			}
		}()
	}
	r.db, err = openState(r.layout.stateDB())
	if err != nil {
		return nil, fmt.Errorf("open runner state: %w", err)
	}
	// Opening state creates the root on first start. Git records and reports
	// resolved paths, so the sandbox must mount the mirror at that path too.
	r.layout.root, err = filepath.EvalSymlinks(r.layout.root)
	if err != nil {
		_ = r.db.Close()
		return nil, fmt.Errorf("resolve runner root: %w", err)
	}
	if err := r.loadAttempts(); err != nil {
		_ = r.db.Close()
		return nil, fmt.Errorf("load runner attempts: %w", err)
	}
	if err := r.loadWorldSlots(); err != nil {
		_ = r.db.Close()
		return nil, fmt.Errorf("load world slots: %w", err)
	}
	return r, nil
}

// Run adopts existing units and syncs until ctx is cancelled. It waits for
// watchers before closing the local state database and releasing the runtime lock.
func (r *Runner) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.runCtx = ctx
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.runCtx = nil
		r.mu.Unlock()
		cancel()
		r.running.Wait()
		r.pushing.Wait()
		_ = r.db.Close()
		if r.runtimeLock != nil {
			_ = r.runtimeLock.Close()
		}
	}()
	r.layout.removeAbandoned()
	r.running.Go(func() { r.drainLoop(ctx) })
	if r.units != nil {
		if err := sandbox.WriteEtc(r.layout.etcDir()); err != nil {
			return err
		}
		r.checkNix(ctx)
	}
	r.pushing.Go(func() { r.pushLoop(ctx) })
	if err := r.adopt(ctx); err != nil {
		return err
	}
	r.running.Go(func() { r.reconcileDiskLoop(ctx) })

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
			if err := r.upload(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("upload attempt data", "error", err)
			}
			r.startRecheck(ctx)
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
	if err := r.refreshMachine(ctx); err != nil {
		return err
	}
	req, err := r.request()
	if err != nil {
		return err
	}
	call, cancel := r.apiContext(ctx)
	defer cancel()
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

// labels returns the configured labels and the Nix system's, sorted and unique.
// It runs with mu held.
func (r *Runner) labels() []string {
	labels := slices.Clone(r.cfg.Labels)
	if r.nixSystem != "" {
		labels = append(labels, "system/"+r.nixSystem)
	}
	slices.Sort(labels)
	return slices.Compact(labels)
}

func (r *Runner) request() (*apiv1.SyncRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	items, err := r.heldWorkItems()
	if err != nil {
		return nil, fmt.Errorf("list held work items: %w", err)
	}
	canRun := r.units != nil && r.nixReady && r.cfg.Slots["build"] > 0
	free := make(map[string]int, len(r.cfg.Slots))
	for slot, total := range r.cfg.Slots {
		free[slot] = 0
		if canRun {
			free[slot] = total - r.heldSlot(slot)
		}
	}
	req := &apiv1.SyncRequest{
		Build:                      r.cfg.Build,
		Labels:                     r.labels(),
		EnvironmentError:           r.environmentError(),
		SupportsGateBase:           true,
		SupportsSpread:             true,
		SupportsStructuralSpread:   true,
		SupportsScreenedWorldCalls: true,
	}
	if canRun {
		req.TotalSlots = make(map[string]int32, len(r.cfg.Slots))
		for slot, count := range r.cfg.Slots {
			req.TotalSlots[slot] = int32(min(count, math.MaxInt32))
		}
	}
	req.RemovalFailures, req.DiskBytes = r.layout.removalStatus()
	maps.Copy(req.DiskBytes, r.diskBytes)
	req.DiskOrphans = maps.Clone(r.diskOrphans)
	req.CredentialMatches = maps.Clone(r.credentialMatches)
	for _, a := range r.waiting {
		if a.phase == ended || a.waitsForEvents() {
			continue
		}
		slots := r.additionalSlots(a, a.waitingSlots())
		for slot, count := range slots {
			free[slot] = max(0, free[slot]-int(count))
		}
		req.BuildQueued = req.BuildQueued || slots["build"] > 0
	}
	req.FreeSlots = make(map[string]int32, len(free))
	for slot, count := range free {
		req.FreeSlots[slot] = int32(min(max(0, count), math.MaxInt32))
	}
	for _, id := range slices.Sorted(maps.Keys(r.attempts)) {
		a := r.attempts[id]
		req.Attempts = append(req.Attempts, &apiv1.AttemptReport{
			AttemptId:  id,
			Generation: a.lease.GetGeneration(),
			Turns:      a.rebaseUsageReports(),
		})
	}
	req.WorkItems = items
	r.addPushes(req)
	for _, digest := range slices.Sorted(maps.Keys(r.pendingMachines)) {
		req.MachineRecords = append(req.MachineRecords, &apiv1.MachineRecord{Digest: digest, Record: r.pendingMachines[digest]})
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
	return req, nil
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

// resultReady runs with mu held. Settlement can delete unsent reports and
// fence branch moves, so events, log, round files, command results, the
// journey's world call record and passing pushes must be acknowledged before
// the result leaves the runner. A successful workflow discovery also waits for
// salvage, so the next grant can recover the partial work from its recorded
// push.
func (r *Runner) resultReady(a *attempt) bool {
	if a.phase != ended || a.result == nil || a.eventsAcked != a.eventsTotal || a.logAcked != a.logTotal {
		return false
	}
	if a.lease.GetRole() == "journey-runner" && !a.worldCallsHeld {
		return false
	}
	id := a.lease.GetAttemptId()
	var pending bool
	err := r.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM round_files WHERE attempt_id = ?)
		OR EXISTS (SELECT 1 FROM command_results WHERE attempt_id = ?)
		OR EXISTS (SELECT 1 FROM pushes WHERE attempt_id = ? AND (kind = ? OR ?) AND state IN (?, ?))`,
		id, id, id, pushPassing, a.result.GetOutcome() == string(measures.OutcomeDone), pushIntent, pushPushed).Scan(&pending)
	return err == nil && !pending
}

func (r *Runner) receive(ctx context.Context, response *apiv1.SyncResponse) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.acceptsTerminalEvents = response.GetAcceptsTerminalEvents()
	for _, digest := range response.GetMachineRecordsAcknowledged() {
		delete(r.pendingMachines, digest)
	}
	if err := r.receivePushes(response); err != nil {
		return err
	}
	for _, pool := range response.GetReadPlanUsage() {
		r.startProbe(ctx, pool)
	}
	if timeout, commit := time.Duration(response.GetCommandTimeoutMillis())*time.Millisecond, response.GetConfigCommit(); timeout > 0 && commit != "" && r.hold != nil {
		settings := envSettings{
			shell:          response.GetEnvironment().GetShell(),
			timeout:        timeout,
			commit:         commit,
			rejectedCommit: response.GetRejectedConfigCommit(),
		}
		// Repeated syncs with the same settings leave an in-flight probe valid.
		if r.target == nil || *r.target != settings {
			r.target = &settings
		}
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
		if a := r.attempts[id]; a != nil && (a.runningCommandStep() || r.developmentBuilding(id)) {
			// The acknowledgement repeats while we report the attempt.
			// Keep it held until the operation releases its writable mounts.
			continue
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
// and returns the new attempts. It commits before startWaiting creates any
// work directory. A release never marks an item that any lease in the same
// answer names, including a lease whose attempt is already held, so taking in
// the same answer twice leaves the item kept. It runs with mu held.
func (r *Runner) takeInLeases(response *apiv1.SyncResponse) ([]*attempt, error) {
	var granted []*attempt
	seen := make(map[string]bool)
	leased := make(map[string]bool)
	for _, lease := range response.GetGranted() {
		if item := lease.GetWorkItem(); item != "" {
			leased[item] = true
		}
		id := lease.GetAttemptId()
		if r.attempts[id] == nil && !seen[id] {
			seen[id] = true
			granted = append(granted, &attempt{lease: lease, phase: waiting, timeLeft: time.Duration(lease.GetTimeLeftMillis()) * time.Millisecond})
		}
	}
	var released []string
	for _, item := range response.GetReleased() {
		if !leased[item] {
			released = append(released, item)
		}
	}
	if len(granted) == 0 && len(released) == 0 {
		return nil, nil
	}
	// Deliberate duplication: recordRoundFiles, forgetAttempt and forgetWorkItemLocked in runner/state.go
	// also begin, roll back on error, and commit their own transactions. Share the
	// wrapper if runner.db transactions need a common cancellation or retry policy.
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, item := range released {
		if err := markWorkItemReleased(tx, item); err != nil {
			return nil, err
		}
	}
	for _, a := range granted {
		if err := writeAttempt(tx, a); err != nil {
			return nil, err
		}
		// An invalid work item name never gets a directory.
		if kind, _ := kindOf(a.lease); !kind.mirrorOnly && pathname.ValidComponent(a.lease.GetWorkItem()) {
			if err := recordWorkItem(tx, a.lease.GetWorkItem()); err != nil {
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
		// Finish replaying a completed turn before appending a terminal event.
		if a.cancelPrepare != nil || a.replayingEvents {
			if !a.stopRequested {
				a.stopRequested = true
				if err := r.saveAttempt(a); err != nil {
					return err
				}
			}
			if a.cancelPrepare != nil {
				a.cancelPrepare()
			}
			return nil
		}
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
	if job := a.delivery; job != nil && job.step != runningTurn {
		if job.cancelCommand != nil {
			job.cancelCommand()
			return nil
		}
		return r.endAttempt(a, deliveryResult(job.result, measures.OutcomeStopped, ""))
	}
	if a.activeRequest != nil {
		a.activeRequest.cancel(errTurnEnded)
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

// startWaiting runs with mu held. An attempt first runs its preparation
// steps, then waits for the slots of its unit and holds them until it exits.
//
// Waiting attempts are considered by their work item's place in the work
// order, a lease without a place last, then by arrival. A step that cannot
// start claims the kinds of slot it needs, and no lower-ranked step is given a
// slot of a claimed kind, so a step that needs several slots is not starved
// by steps that need one. A preparing attempt already holds its preparation
// slots. A waiting journey claims only capacity beyond its recorded world.
func (r *Runner) startWaiting(ctx context.Context) error {
	// An adopted unit can finish before the first sync. Wait for a machine
	// snapshot before it can cause more target commands to start.
	if ctx.Err() != nil || r.machineDigest == "" {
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
	busy := make(map[string]*attempt)
	for _, a := range r.attempts {
		if a.runningCommandStep() || r.developmentBuilding(a.lease.GetAttemptId()) {
			busy[a.lease.GetWorkItem()] = a
		}
	}
	queued := r.waiting[:0]
	for _, a := range r.waiting {
		if a.phase == ended {
			continue
		}
		item := a.lease.GetWorkItem()
		if other := busy[item]; r.releasing[item] || other != nil && other != a {
			queued = append(queued, a)
			continue
		}
		if a.phase == waiting && a.stopRequested && a.cancelPrepare == nil && !a.replayingEvents {
			if err := r.finishAttempt(a, measures.OutcomeStopped); err != nil {
				return err
			}
			continue
		}
		if a.waitsForEvents() {
			queued = append(queued, a)
			continue
		}
		if a.serviceRelease != nil {
			select {
			case err := <-a.serviceRelease:
				a.serviceRelease = nil
				if err != nil {
					if err := r.finishPrepare(a, prepareOutcome{err: fmt.Errorf("release stale attempt services: %w", err)}); err != nil {
						return err
					}
					continue
				}
			default:
				queued = append(queued, a)
				continue
			}
		}
		kind, _ := kindOf(a.lease)
		if r.units == nil && !kind.mirrorOnly {
			if err := r.finishAttempt(a, measures.OutcomeFailed); err != nil {
				return err
			}
			continue
		}
		if a.prepared == nil {
			slots := r.additionalSlots(a, a.prepareSlots())
			if int(slots["build"]) > r.cfg.Slots["build"] {
				// No amount of waiting gives this runner a build slot.
				if err := r.finishAttempt(a, measures.OutcomeFailed); err != nil {
					return err
				}
				continue
			}
			queued = append(queued, a)
			if a.cancelPrepare != nil {
				continue
			}
			if !anyClaimed(claimed, slots) && (slots["build"] == 0 || r.nixReady) && r.fits(slots) {
				r.prepare(ctx, a)
				busy[item] = a
			} else {
				for slot, count := range slots {
					claimed[slot] = claimed[slot] || count > 0
				}
			}
			continue
		}
		slots := r.additionalSlots(a, a.waitingSlots())
		if r.fits(slots) && !anyClaimed(claimed, slots) {
			if a.phase == started && a.delivery.step.usesBuild() {
				if a.delivery.step == nextReload {
					r.startReload(ctx, a)
				} else {
					r.startCheck(ctx, a)
				}
				busy[item] = a
			} else if err := r.startAttempt(ctx, a); err != nil {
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

func (a *attempt) runningCommandStep() bool {
	return a.cancelPrepare != nil || a.activeRequest != nil || a.delivery != nil && a.delivery.cancelCommand != nil
}

func (a *attempt) waitingSlots() map[string]int32 {
	slots := a.turnLease().GetSlots()
	if a.prepared == nil && a.phase == waiting {
		var preparation map[string]int32
		if a.cancelPrepare == nil {
			preparation = a.prepareSlots()
		}
		if kind, ok := kindOf(a.lease); !ok || !kind.reservesModelSlots {
			return preparation
		}
		// Admission also reserves the upcoming model slots while preparation
		// waits or runs. Overlapping requirements count once for sequential steps.
		if preparation != nil {
			for slot, count := range slots {
				preparation[slot] = max(preparation[slot], count)
			}
			return preparation
		}
	}
	if a.phase == started && a.delivery.step.usesBuild() {
		return map[string]int32{"build": 1}
	}
	return slots
}

func (a *attempt) prepareSlots() map[string]int32 {
	if kind, ok := kindOf(a.lease); ok {
		return kind.prepareSlots(a)
	}
	return nil
}

// additionalSlots runs with mu held. It copies the step's needs because
// waitingSlots can return the lease's own map. Preparation and recorded
// worlds already account for part or all of the attempt's VM need.
func (r *Runner) additionalSlots(a *attempt, slots map[string]int32) map[string]int32 {
	slots = maps.Clone(slots)
	vm := slots["vm"]
	if vm <= 0 {
		return slots
	}
	needed := int(vm)
	if a.cancelPrepare != nil {
		needed = 0
	} else {
		for _, world := range r.worldVM {
			if world.start == a.lease.GetAttemptId() {
				needed = max(0, needed-world.vm)
			}
		}
	}
	if needed == 0 {
		delete(slots, "vm")
	} else {
		slots["vm"] = int32(needed)
	}
	return slots
}

func (a *attempt) waitsForEvents() bool {
	return a.eventsAcked < a.eventsTotal && (a.phase == started && a.delivery != nil && a.delivery.step == nextTurn ||
		a.waitingAfterTurn())
}

func (a *attempt) waitingAfterTurn() bool {
	return a.phase == waiting && (a.rebaseTurn != nil || a.readRepair != nil)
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
	for slot, count := range a.turnLease().GetSlots() {
		r.held[slot] += direction * int(count)
	}
	a.reserved = direction > 0
}

// heldSlot runs with mu held. Recorded worlds occupy VM slots until teardown.
// A journey world's slots are already in held while its starter is preparing
// or running a turn.
func (r *Runner) heldSlot(slot string) int {
	held := r.held[slot]
	if slot == "vm" {
		for _, dev := range r.developVM {
			held += dev.vm
		}
		for _, world := range r.worldVM {
			if a := r.attempts[world.start]; a == nil || (!a.reserved && a.cancelPrepare == nil) {
				held += world.vm
			}
		}
	}
	return held
}

func (r *Runner) fits(slots map[string]int32) bool {
	for slot, count := range slots {
		if int(count) > r.cfg.Slots[slot]-r.heldSlot(slot) {
			return false
		}
	}
	return true
}

// jitter spreads a delay over its upper half so that repeated callers do not
// retry in step.
//
// Deliberate duplication: controlplane/branches.go, controlplane/budget/budget.go
// and internal/issuegraph/graphql.go also back off with jitter. Share the policy
// when the callers need the same cap and stopping rule.
func jitter(d time.Duration) time.Duration {
	return d/2 + rand.N(d/2)
}

// retryObservation repeats a read whose outcome is unknown until the caller's
// deadline. A confirmed absence is a successful observation.
func retryObservation(ctx context.Context, observe func() error) error {
	delay := 100 * time.Millisecond
	var err error
	for ctx.Err() == nil {
		if err = observe(); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(jitter(delay)):
		}
		delay = min(2*delay, time.Second)
	}
	return errors.Join(err, ctx.Err())
}
