package control

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

type jobFunc func(context.Context, jobs.Context, issue.Snapshot) (issue.Update, error)

func (f jobFunc) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	return f(ctx, c, o)
}

// fakeContext runs a job with no store, worktree or agent.
type fakeContext struct {
	ask   func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error)
	turns []jobs.Turn

	tree     jobs.Work // what open and checkout return
	resuming bool
}

func (c *fakeContext) Open(context.Context, string) (jobs.Work, error) { return c.worktree(), nil }

func (c *fakeContext) Checkout(context.Context, string, bool) (jobs.Work, error) {
	return c.worktree(), nil
}

func (c *fakeContext) worktree() jobs.Work {
	if c.tree == nil {
		return &fakeTree{}
	}
	return c.tree
}

func (c *fakeContext) Resume(string, any) bool { return c.resuming }

func (c *fakeContext) Save(string, any) {}

func (c *fakeContext) Stamp(*ledger.Attempt) {}

func (c *fakeContext) WithSlot(_ context.Context, fn func(jobs.Slot) error) error {
	return fn(fakeSlot{c})
}

type fakeSlot struct{ c *fakeContext }

func (s fakeSlot) Ask(_ context.Context, _ jobs.Work, rec *ledger.Attempt, t jobs.Turn) (jobs.Reply, error) {
	s.c.turns = append(s.c.turns, t)
	return s.c.ask(rec, t)
}

// Reject dropping the update when the job also fails, which would lose the
// spend of an attempt that finished before the failure.
func TestFailedJobStoresWhatFinished(t *testing.T) {
	f := newFixture(t)
	failure := errors.New("the next step failed")
	finished := doneRow(config.RoleScout, withStarted(time.Now()))
	finished.Cost = 1.5
	m := jobFunc(func(context.Context, jobs.Context, issue.Snapshot) (issue.Update, error) {
		return issue.Completed{finished}, failure
	})
	o := observed{Snapshot: issue.Snapshot{Issue: openIssue()}}

	for range 2 {
		if err := f.s.perform(m, o)(t.Context(), jobOf(o)); !errors.Is(err, failure) {
			t.Fatalf("error = %v, want the job's failure", err)
		}
	}

	if got := f.ledger(); len(got) != 1 || got[0].Cost != 1.5 {
		t.Errorf("ledger = %+v, want the finished attempt once", got)
	}
}

// Reject a job admitted with a slot claiming a second one, which waits forever
// when it holds the last, and a job admitted without one asking for free.
func TestJobAsksOnlyWithASlot(t *testing.T) {
	f := newFixture(t)
	s := f.s
	s.setSlots(1)
	takeSlot(t, s, 7)
	brief, cancelBrief := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancelBrief()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var kept jobs.Slot
	ran := false
	if err := s.attempts.Context(&attempt.Job{Issue: 8}).WithSlot(brief, func(jobs.Slot) error { ran = true; return nil }); err == nil || ran {
		t.Errorf("a job without a slot ran while the only slot was held: err %v, ran %t", err, ran)
	}
	if err := s.attempts.Context(&attempt.Job{Issue: 7, Slotted: true}).WithSlot(ctx, func(slot jobs.Slot) error { kept = slot; return nil }); err != nil {
		t.Fatalf("a job that holds the only slot could not use it: %v", err)
	}

	if _, err := kept.Ask(t.Context(), &attempt.Tree{}, &ledger.Attempt{Role: config.RoleScout}, jobs.Turn{}); !errors.Is(err, attempt.ErrSlotReleased) {
		t.Errorf("asking with a slot kept after its call = %v, want %v", err, attempt.ErrSlotReleased)
	}
}
