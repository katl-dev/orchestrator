package diagnose

import (
	"context"
	"errors"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// fakeContext runs a diagnosis with no store, worktree or agent. It is its own
// slot.
type fakeContext struct {
	jobs.Context
	ask func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error)
}

func (c fakeContext) Open(context.Context, string) (jobs.Work, error) { return nil, nil }

func (c fakeContext) WithSlot(_ context.Context, fn func(jobs.Slot) error) error { return fn(c) }

func (c fakeContext) Ask(_ context.Context, _ jobs.Work, rec *ledger.Attempt, t jobs.Turn) (jobs.Reply, error) {
	return c.ask(rec, t)
}

type fakeDirs string

func (d fakeDirs) IssueDir(int) string { return string(d) }

type fakeFacts struct{}

func (fakeFacts) IssueText(context.Context, issue.Snapshot) (string, error) {
	return "why did it stop", nil
}

func (fakeFacts) WriteLinkedWork(context.Context, *brief.Brief, int) error { return nil }

func (fakeFacts) WriteStop(*brief.Brief, issue.Snapshot) {}

func (fakeFacts) WriteOpenIssues(context.Context, *brief.Brief, int) error { return nil }

func (fakeFacts) SyncBuild(context.Context) (string, error) { return "", nil }

// Reject retrying a diagnosis that failed, which loops on a broken kindling,
// and spending one that kindling itself stopped.
func TestDiagnosisSpendsAFailureButNotAStop(t *testing.T) {
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleDiagnoser: {Profiles: []string{"two/c/low"}}}}
	j := &Job{
		cfg: func() *config.Config { return cfg }, base: func() string { return "origin/main" },
		family: func(string) string { return "c" }, dirs: fakeDirs(t.TempDir()), facts: fakeFacts{},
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
			c := fakeContext{ask: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) { return jobs.Reply{}, tt.err }}
			stop := ledger.Statement{Cause: ledger.CauseHarness}

			update, err := j.With(Order{Stop: stop}).Run(t.Context(), c, issue.Snapshot{Issue: github.Issue{Number: 7, State: "open"}})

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
			if got.Outcome != ledger.OutcomeFailed || got.Detail != "harness broke" || got.Statement == nil || got.Statement.Cause != ledger.CauseHarness {
				t.Errorf("attempt = %+v, want a failure that keeps the stop", got)
			}
		})
	}
}
