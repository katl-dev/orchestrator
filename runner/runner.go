// Package runner pulls leases and executes their model steps through the agent layer.
package runner

import (
	"context"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

const (
	syncInterval   = 5 * time.Second
	syncTimeout    = 10 * time.Second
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
}

// Runner holds leases and pending results for the lifetime of one process.
type Runner struct {
	cfg          Config
	execute      func(context.Context, *apiv1.Lease) *apiv1.AttemptResult
	runtimeLimit time.Duration

	mu           sync.Mutex
	attempts     map[string]*attempt
	waiting      []*attempt
	held         map[string]int
	running      sync.WaitGroup
	resultOffset int
}

type attempt struct {
	lease    *apiv1.Lease
	timeLeft time.Duration
	cancel   context.CancelFunc
	result   *apiv1.AttemptResult
}

// New creates a runner with no held leases. Execution capacity stays at zero
// until there is a launcher that enforces the attempt's access boundary.
func New(cfg Config) *Runner {
	cfg.Labels = append(slices.Clone(cfg.Labels), slices.Collect(maps.Keys(cfg.Harnesses))...)
	slices.Sort(cfg.Labels)
	cfg.Labels = slices.Compact(cfg.Labels)
	cfg.Slots = maps.Clone(cfg.Slots)
	cfg.Harnesses = maps.Clone(cfg.Harnesses)
	return &Runner{cfg: cfg, runtimeLimit: attemptTimeout, attempts: make(map[string]*attempt), held: make(map[string]int)}
}

// Run syncs until ctx is cancelled, then waits for its child processes to exit.
// A runner has one sync loop.
func (r *Runner) Run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		r.running.Wait()
	}()

	backoff := syncInterval
	for ctx.Err() == nil {
		delay := syncInterval
		if err := r.sync(ctx); err != nil {
			delay = backoff/2 + rand.N(backoff/2)
			backoff = min(backoff*2, maxBackoff)
		} else {
			backoff = syncInterval
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (r *Runner) sync(ctx context.Context) error {
	call, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	headers, _ := metadata.FromOutgoingContext(call)
	if headers == nil {
		headers = metadata.MD{}
	}
	headers.Set("authorization", "Bearer "+r.cfg.Token)
	response, err := r.cfg.Client.Sync(metadata.NewOutgoingContext(call, headers), r.request())
	if err != nil {
		return err
	}
	r.receive(ctx, response)
	return nil
}

func (r *Runner) request() *apiv1.SyncRequest {
	r.mu.Lock()
	defer r.mu.Unlock()

	free := make(map[string]int, len(r.cfg.Slots))
	for slot, total := range r.cfg.Slots {
		free[slot] = 0
		if r.execute != nil {
			free[slot] = total - r.held[slot]
		}
	}
	req := &apiv1.SyncRequest{Build: r.cfg.Build, Labels: r.cfg.Labels}
	for _, a := range r.waiting {
		for slot, count := range a.lease.GetSlots() {
			free[slot] = max(0, free[slot]-int(count))
		}
		req.BuildQueued = req.BuildQueued || a.lease.GetSlots()["build"] > 0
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
	r.addResults(req)
	return req
}

// Running and ended leases both get an identity report first. Results share
// the remaining space and rotate so an unacknowledged result cannot monopolize
// it. A result that needs more space stays in memory for keyed uploads.
func (r *Runner) addResults(req *apiv1.SyncRequest) {
	var pending []*apiv1.AttemptReport
	for _, report := range req.Attempts {
		if r.attempts[report.AttemptId].result != nil {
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
		report.Result = r.attempts[report.AttemptId].result
		extra := proto.Size(wrapped) - base
		if extra > remaining {
			report.Result = nil
		} else {
			remaining -= extra
		}
	}
}

func (r *Runner) receive(ctx context.Context, response *apiv1.SyncResponse) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, lease := range response.GetGranted() {
		id := lease.GetAttemptId()
		if _, exists := r.attempts[id]; !exists {
			a := &attempt{lease: lease, timeLeft: time.Duration(lease.GetTimeLeftMillis()) * time.Millisecond}
			r.attempts[id] = a
			r.waiting = append(r.waiting, a)
		}
	}
	for _, renewal := range response.GetRenewed() {
		if a := r.attempts[renewal.GetAttemptId()]; a != nil {
			a.timeLeft = time.Duration(renewal.GetTimeLeftMillis()) * time.Millisecond
		}
	}
	for _, id := range response.GetStop() {
		r.stop(id)
	}
	for _, id := range response.GetAcknowledged() {
		r.stop(id)
		delete(r.attempts, id)
	}
	r.startWaiting(ctx)
}

func (r *Runner) stop(id string) {
	a := r.attempts[id]
	switch {
	case a == nil || a.result != nil:
	case a.cancel != nil:
		a.cancel()
	default:
		a.result = &apiv1.AttemptResult{Outcome: string(measures.OutcomeStopped), UsageSequence: 1}
	}
}

// startWaiting runs with mu held. Each step acquires all its slots in one
// operation, and the same slots stay reserved until its process has exited.
func (r *Runner) startWaiting(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	waiting := r.waiting[:0]
	for _, a := range r.waiting {
		if a.result != nil {
			continue
		}
		if r.execute == nil {
			a.result = &apiv1.AttemptResult{Outcome: string(measures.OutcomeFailed)}
			continue
		}
		if !r.fits(a.lease.GetSlots()) {
			waiting = append(waiting, a)
			continue
		}

		for slot, count := range a.lease.GetSlots() {
			r.held[slot] += int(count)
		}
		attemptCtx, cancel := context.WithTimeout(ctx, r.runtimeLimit)
		a.cancel = cancel
		r.running.Add(1)
		go r.runAttempt(ctx, attemptCtx, a)
	}
	clear(r.waiting[len(waiting):])
	r.waiting = waiting
}

func (r *Runner) runAttempt(ctx, attemptCtx context.Context, a *attempt) {
	defer r.running.Done()
	result := r.execute(attemptCtx, a.lease)

	r.mu.Lock()
	defer r.mu.Unlock()
	if attemptCtx.Err() != nil {
		result.Outcome = string(measures.OutcomeStopped)
		result.UsageFinal = false
	}
	a.cancel()
	a.cancel = nil
	a.result = result
	for slot, count := range a.lease.GetSlots() {
		r.held[slot] -= int(count)
	}
	r.startWaiting(ctx)
}

func (r *Runner) fits(slots map[string]int32) bool {
	for slot, count := range slots {
		if int(count) > r.cfg.Slots[slot]-r.held[slot] {
			return false
		}
	}
	return true
}
