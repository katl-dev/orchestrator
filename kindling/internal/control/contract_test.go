package control

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

type jobFunc func(context.Context, jobContext, observed) (jobUpdate, error)

func (f jobFunc) run(ctx context.Context, c jobContext, o observed) (jobUpdate, error) {
	return f(ctx, c, o)
}

// fakeContext runs a job with no store, worktree or agent.
type fakeContext struct {
	ask   func(*Attempt, jobTurn) (jobReply, error)
	turns []jobTurn

	tree     workTree // what open and checkout return
	resuming bool
}

func (c *fakeContext) open(context.Context, string) (workTree, error) { return c.worktree(), nil }

func (c *fakeContext) checkout(context.Context, string, bool) (workTree, error) {
	return c.worktree(), nil
}

func (c *fakeContext) worktree() workTree {
	if c.tree == nil {
		return &fakeTree{}
	}
	return c.tree
}

func (c *fakeContext) resume(string, any) bool { return c.resuming }

func (c *fakeContext) save(string, any) {}

func (c *fakeContext) stamp(*Attempt) {}

func (c *fakeContext) withSlot(_ context.Context, fn func(jobSlot) error) error {
	return fn(fakeSlot{c})
}

type fakeSlot struct{ c *fakeContext }

func (s fakeSlot) ask(_ context.Context, _ workTree, rec *Attempt, t jobTurn) (jobReply, error) {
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
	m := jobFunc(func(context.Context, jobContext, observed) (jobUpdate, error) {
		return completed{finished}, failure
	})
	o := observed{issue: openIssue()}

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
	s.config().Slots = 1
	s.mu.Lock()
	s.holdLocked(7)
	s.mu.Unlock()
	brief, cancelBrief := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancelBrief()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var kept jobSlot
	ran := false
	if err := (jobRun{s, &job{issue: 8}}).withSlot(brief, func(jobSlot) error { ran = true; return nil }); err == nil || ran {
		t.Errorf("a job without a slot ran while the only slot was held: err %v, ran %t", err, ran)
	}
	if err := (jobRun{s, &job{issue: 7, slotted: true}}).withSlot(ctx, func(slot jobSlot) error { kept = slot; return nil }); err != nil {
		t.Fatalf("a job that holds the only slot could not use it: %v", err)
	}

	if _, err := kept.ask(t.Context(), &issueTree{}, &Attempt{Role: config.RoleScout}, jobTurn{}); !errors.Is(err, errSlotReleased) {
		t.Errorf("asking with a slot kept after its call = %v, want %v", err, errSlotReleased)
	}
}

type fakeFacts struct{}

func (fakeFacts) stopStreams(int) (map[string]string, error) { return nil, nil }

func (fakeFacts) diagnosisBrief(context.Context, observed, Statement, map[string]string) (string, error) {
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
		{"switch to a newer build", errSwitching, false},
		{"spend cap", errSpendCap, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &fakeContext{ask: func(*Attempt, jobTurn) (jobReply, error) { return jobReply{}, tt.err }}
			stop := Statement{Cause: causeHarness}

			update, err := j.with(diagnoseOrder{stop: stop}).run(t.Context(), c, observed{issue: openIssue()})

			if !tt.spent {
				if update != nil || !errors.Is(err, tt.err) {
					t.Fatalf("update %+v, err %v; want only the stop", update, err)
				}
				return
			}
			if err != nil || update == nil {
				t.Fatalf("update %+v, err %v; want a spent diagnosis", update, err)
			}
			var d issueDocument
			if err := update.apply(7, &d); err != nil {
				t.Fatal(err)
			}
			if len(d.Ledger.Attempts) != 1 {
				t.Fatalf("ledger = %+v, want one attempt", d.Ledger.Attempts)
			}
			got := d.Ledger.Attempts[0]
			if got.Outcome != outcomeFailed || got.Detail != "harness broke" || got.Statement == nil || got.Statement.Cause != causeHarness {
				t.Errorf("attempt = %+v, want a failure that keeps the stop", got)
			}
		})
	}
}
