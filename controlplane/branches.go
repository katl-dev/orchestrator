package controlplane

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"
)

const (
	pushBackoffBase = time.Second
	pushBackoffMax  = 5 * time.Minute
)

// zeroOID is the expected value of a branch that must not exist yet.
const zeroOID = "0000000000000000000000000000000000000000"

// branchRefs reads and moves a WorkItem's branch on the target repository.
type branchRefs interface {
	// BranchHead returns the commit the branch holds, or "" when it is absent.
	BranchHead(ctx context.Context, branch string) (string, error)
	// UpdateBranch moves the branch from before to after in one call, and
	// creates it when before is all zeros. Its error says nothing about
	// whether the move landed.
	UpdateBranch(ctx context.Context, branch, before, after string) error
}

// workItemMover moves WorkItem branches to recorded passing pushes. It is the
// push step of the WorkItem controller; the controller hands it one key at a
// time, so one worker moves an item's branch.
type workItemMover struct {
	store      *Store
	refs       branchRefs
	beforeMove func(ctx context.Context, branch, commit string) error
	// delay returns the wait before the nth retry of the same push.
	delay func(retries int) time.Duration
	now   func() time.Time

	mu     sync.Mutex
	failed map[pushKey]pushRetry
}

type pushKey struct {
	attempt string
	number  int64
}

// pushRetry is memory only: a restart reads the branch again at once, which
// is the safe first step.
type pushRetry struct {
	retries   int
	notBefore time.Time
}

// NewBranchStep reconciles each WorkItem's recorded pushes: for a
// passing round that the lease fence still admits, it moves the branch.
// beforeMove prepares the admitted head after the branch compare succeeds.
func NewBranchStep(store *Store, refs branchRefs, beforeMove func(context.Context, string, string) error) func(context.Context, Key) (time.Duration, error) {
	mover := &workItemMover{
		store: store, refs: refs, beforeMove: beforeMove, delay: pushBackoff, now: time.Now,
		failed: make(map[pushKey]pushRetry),
	}
	return mover.reconcile
}

// pushBackoff is capped exponential backoff with full jitter.
//
// Deliberate duplication: controlplane/budget/budget.go and runner/runner.go
// also back off with jitter, each in a loop of its own with its own cap and
// jitter shape. Join them if a fourth caller needs the same shape.
func pushBackoff(retries int) time.Duration {
	ceiling := pushBackoffMax
	if retries < 20 {
		ceiling = min(ceiling, pushBackoffBase<<retries)
	}
	return max(time.Millisecond, rand.N(ceiling))
}

func (m *workItemMover) reconcile(ctx context.Context, key Key) (time.Duration, error) {
	pushes, err := m.store.pendingPushes(ctx, key.ID)
	if err != nil {
		return 0, err
	}
	var next time.Duration
	for _, push := range pushes {
		wait, err := m.step(ctx, push)
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil
			}
			slog.Warn("move WorkItem branch", "work_item", key.ID, "attempt", push.AttemptID, "push", push.Number, "error", err)
			wait = m.retryLater(push)
		}
		if wait > 0 && (next == 0 || wait < next) {
			next = wait
		}
	}
	return next, nil
}

// retryLater schedules the next pass for a push that is still pending.
func (m *workItemMover) retryLater(push PendingPush) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := pushKey{push.AttemptID, push.Number}
	retry := m.failed[id]
	wait := m.delay(retry.retries)
	retry.retries++
	retry.notBefore = m.now().Add(wait)
	m.failed[id] = retry
	return wait
}

func (m *workItemMover) forget(push PendingPush) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.failed, pushKey{push.AttemptID, push.Number})
}

// waiting returns the time left of a backoff that a store notification
// interrupted, so a wakeup that is not the retry's own does not shorten it.
func (m *workItemMover) waiting(push PendingPush) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.failed[pushKey{push.AttemptID, push.Number}].notBefore.Sub(m.now())
}

// step takes one pending push as far as the branch read allows. A nonzero
// wait asks for another pass after it. An error leaves the push pending and
// is retried with backoff.
//
// A repeat of this step is safe: the push stays pending until its outcome is
// recorded, every pass reads the branch first, and a branch already at the
// commit is recorded as moved.
func (m *workItemMover) step(ctx context.Context, push PendingPush) (time.Duration, error) {
	if left := m.waiting(push); left > 0 {
		return left, nil
	}
	// A grant made before attempts named their branch cannot say which branch
	// to move. The commit stays recorded, as a salvage copy.
	if push.Branch == "" {
		return m.hold(ctx, push)
	}
	admitted, err := m.store.pushAdmitted(ctx, push.AttemptID, push.Number)
	if err != nil {
		return 0, err
	}
	if !admitted {
		return m.hold(ctx, push)
	}

	head, err := m.refs.BranchHead(ctx, push.Branch)
	if err != nil {
		return 0, fmt.Errorf("read branch: %w", err)
	}
	expected := expectedHead(push.ExpectedHead)
	if head == push.Commit {
		return m.resolve(ctx, push, PushMoved)
	}
	// The read took time. A sync or a lease reconciliation can have ended the
	// attempt, recorded a newer push or granted a replacement meanwhile, and
	// the fence is read again before anything is decided or sent. An update
	// already in flight when the fence closes is the limit the design accepts.
	if admitted, err := m.store.pushAdmitted(ctx, push.AttemptID, push.Number); err != nil {
		return 0, err
	} else if !admitted {
		return m.hold(ctx, push)
	}
	if head != expected {
		return m.resolve(ctx, push, PushCompareFailed)
	}
	if err := m.beforeMove(ctx, push.Branch, push.Commit); err != nil {
		return 0, fmt.Errorf("prepare branch move: %w", err)
	}
	// Preparing the head can take time. A label already applied stays, but
	// the push must still be admitted before the branch can move.
	if admitted, err := m.store.pushAdmitted(ctx, push.AttemptID, push.Number); err != nil {
		return 0, err
	} else if !admitted {
		return m.hold(ctx, push)
	}

	// The call's error is not read as an outcome: a repeat of a completed
	// move and a stale compare both fail the same way. Only the read decides.
	before := expected
	if expected == "" {
		before = zeroOID
	}
	if err := m.refs.UpdateBranch(ctx, push.Branch, before, push.Commit); err != nil {
		slog.Warn("update WorkItem branch", "attempt", push.AttemptID, "push", push.Number, "error", err)
	}
	head, err = m.refs.BranchHead(ctx, push.Branch)
	switch {
	case err != nil:
		return 0, fmt.Errorf("read branch after update: %w", err)
	case head == push.Commit:
		return m.resolve(ctx, push, PushMoved)
	case head == expected:
		return 0, fmt.Errorf("branch still at %q after update", expected)
	}
	return m.resolve(ctx, push, PushCompareFailed)
}

func (m *workItemMover) resolve(ctx context.Context, push PendingPush, outcome PushOutcome) (time.Duration, error) {
	if err := m.store.RecordPushOutcome(ctx, push.AttemptID, push.Number, outcome); err != nil {
		return 0, err
	}
	m.forget(push)
	return 0, nil
}

// expectedHead is the branch value that matches a push's replaced head: ""
// stands for an absent branch.
func expectedHead(replaces string) string {
	if strings.Trim(replaces, "0") == "" {
		return ""
	}
	return replaces
}

// hold resolves a push the lease fence does not admit: its commit stays
// recorded and the branch is left alone.
func (m *workItemMover) hold(ctx context.Context, push PendingPush) (time.Duration, error) {
	return m.resolve(ctx, push, PushHeld)
}
