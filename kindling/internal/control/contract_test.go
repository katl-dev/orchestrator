package control

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

type jobFunc func(context.Context, jobs.Context, issue.Snapshot) (issue.Update, error)

func (f jobFunc) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	return f(ctx, c, o)
}

// Reject dropping the update when the job also fails, which would lose the
// spend of an attempt that finished before the failure.
func TestFailedJobStoresWhatFinished(t *testing.T) {
	f := newFixture(t)
	failure := errors.New("the next step failed")
	finished := decidetest.DoneRow(config.RoleScout, decidetest.WithStarted(time.Now()))
	finished.Cost = 1.5
	m := jobFunc(func(context.Context, jobs.Context, issue.Snapshot) (issue.Update, error) {
		return issue.Completed{finished}, failure
	})
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}}}

	for range 2 {
		if err := f.s.perform(m, o)(t.Context(), jobOf(o)); !errors.Is(err, failure) {
			t.Fatalf("error = %v, want the job's failure", err)
		}
	}

	if got := f.ledger(); len(got) != 1 || got[0].Cost != 1.5 {
		t.Errorf("ledger = %+v, want the finished attempt once", got)
	}
}
