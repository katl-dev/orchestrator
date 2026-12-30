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
)

type jobFunc func(context.Context, jobs.Context, issue.Snapshot) (issue.Update, error)

func (f jobFunc) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	return f(ctx, c, o)
}

// fakeContext runs a job with no store, worktree or agent.
type fakeContext struct {
	ask   func(*issue.Attempt, jobs.Turn) (jobs.Reply, error)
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

func (c *fakeContext) Stamp(*issue.Attempt) {}

func (c *fakeContext) WithSlot(_ context.Context, fn func(jobs.Slot) error) error {
	return fn(fakeSlot{c})
}

type fakeSlot struct{ c *fakeContext }

func (s fakeSlot) Ask(_ context.Context, _ jobs.Work, rec *issue.Attempt, t jobs.Turn) (jobs.Reply, error) {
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

	if _, err := kept.Ask(t.Context(), &attempt.Tree{}, &issue.Attempt{Role: config.RoleScout}, jobs.Turn{}); !errors.Is(err, attempt.ErrSlotReleased) {
		t.Errorf("asking with a slot kept after its call = %v, want %v", err, attempt.ErrSlotReleased)
	}
}

type fakeFacts struct{}

func (fakeFacts) stopStreams(int) (map[string]string, error) { return nil, nil }

func (fakeFacts) diagnosisBrief(context.Context, issue.Snapshot, issue.Statement, map[string]string) (string, error) {
	return "why did it stop", nil
}

// Reject retrying a diagnosis that failed, which loops on a broken kindling,
// and spending one that kindling itself stopped.
func TestDiagnosisSpendsAFailureButNotAStop(t *testing.T) {
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleDiagnoser: {Profiles: []string{"two/c/low"}}}}
	j := &diagnoseJob{
		cfg: func() *config.Config { return cfg }, base: func() string { return "origin/main" },
		family: func(string) string { return "c" }, facts: fakeFacts{},
	}
	for _, tt := range []struct {
		name  string
		err   error
		spent bool
	}{
		{"harness failure", errors.New("harness broke"), true},
		{"switch to a newer build", jobs.ErrSuspended, false},
		{"spend cap", jobs.ErrSpendCap, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &fakeContext{ask: func(*issue.Attempt, jobs.Turn) (jobs.Reply, error) { return jobs.Reply{}, tt.err }}
			stop := issue.Statement{Cause: issue.CauseHarness}

			update, err := j.with(diagnoseOrder{stop: stop}).Run(t.Context(), c, issue.Snapshot{Issue: openIssue()})

			if !tt.spent {
				if update != nil || !errors.Is(err, tt.err) {
					t.Fatalf("update %+v, err %v; want only the stop", update, err)
				}
				return
			}
			if err != nil || update == nil {
				t.Fatalf("update %+v, err %v; want a spent diagnosis", update, err)
			}
			var d issue.Document
			if err := update.Apply(7, &d); err != nil {
				t.Fatal(err)
			}
			if len(d.Ledger.Attempts) != 1 {
				t.Fatalf("ledger = %+v, want one attempt", d.Ledger.Attempts)
			}
			got := d.Ledger.Attempts[0]
			if got.Outcome != issue.OutcomeFailed || got.Detail != "harness broke" || got.Statement == nil || got.Statement.Cause != issue.CauseHarness {
				t.Errorf("attempt = %+v, want a failure that keeps the stop", got)
			}
		})
	}
}
