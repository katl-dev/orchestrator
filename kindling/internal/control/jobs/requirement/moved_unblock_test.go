package requirement

import (
	"context"
	"errors"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Reject spending a grant before launch or dropping the completed judgment
// when a drain interrupts its repair. An interrupted hard stop spends the grant.
func TestInterruptionSpendsTheGrantOnlyOnceLaunched(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancel   bool
		launched bool
	}{
		{name: "cancel before launch", cancel: true},
		{name: "switch before launch"},
		{name: "cancel after launch", cancel: true, launched: true},
		{name: "switch before repair", launched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, o := newRun(t)
			var ctx context.Context
			var cancel context.CancelFunc
			if tc.cancel {
				ctx, cancel = context.WithCancel(t.Context())
			} else {
				ctx, cancel = jobs.WorkContext(t.Context())
			}
			defer cancel()
			stopped := context.Canceled
			c := &jobstest.Context{}
			c.Answer = func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
				if tc.launched && len(c.Turns) == 1 && !tc.cancel {
					return jobs.Reply{Result: []byte(`{"action":"approve"}`), Launched: true}, nil
				}
				cancel()
				return jobs.Reply{Launched: tc.launched && len(c.Turns) == 1}, stopped
			}
			get := func() *config.Config { return r.cfg }

			update, err := New(get, func() string { return "main" }, judges.New(get), r, r, r).Run(ctx, c, o)

			if !tc.launched || !tc.cancel {
				if update != nil || !errors.Is(err, stopped) {
					t.Fatalf("update %+v, err %v, want only the stop", update, err)
				}
				return
			}
			var doc issue.Document
			if err != nil {
				t.Fatal(err)
			}
			if err := update.Apply(7, &doc); err != nil {
				t.Fatal(err)
			}
			if last := doc.Ledger.Last(); last.Outcome != ledger.OutcomeFailed || last.Detail != stopped.Error() || !doc.Ledger.RequirementGrantSpent() {
				t.Errorf("judgment = %+v, want it failed with the grant spent", last)
			}
		})
	}
}

// Reject asking the judge a second time when its turn is interrupted, judging
// on the profile that stopped, and losing what the judgment was made of.
func TestAsksOnceOnAnIndependentProfile(t *testing.T) {
	r, o := newRun(t)
	c := &jobstest.Context{Answer: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		return jobs.Reply{Result: []byte(approval), Launched: true}, nil
	}}

	got := r.run(t, c, o)

	if len(c.Turns) != 1 || !c.Turns[0].Once {
		t.Errorf("turns = %+v, want one turn asked once", c.Turns)
	}
	if got.Profile != "two/d/low" || got.Requirement.Base != "base" || got.Requirement.Answer == nil || got.Requirement.Stop != o.Ledger.Attempts[0].Started {
		t.Errorf("judgment = %+v", got)
	}
}

// The retained merged pull request of an earlier cycle must not end the
// judgment of a reopened issue as stale.
func TestJudgesAReopenedIssue(t *testing.T) {
	r, o := newRun(t)
	o.Ledger.Attempts = append([]ledger.Attempt{{Role: ledger.RoleKindling, Outcome: ledger.OutcomeCompleted, Completion: &ledger.Completion{PR: 70}}}, o.Ledger.Attempts...)
	c := &jobstest.Context{Answer: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
		return jobs.Reply{Result: []byte(approval), Launched: true}, nil
	}}
	get := func() *config.Config { return r.cfg }
	live := mergedRun{r, &github.PR{Number: 70, State: "closed", Merged: true}}

	update, err := New(get, func() string { return "main" }, judges.New(get), r, live, r).Run(t.Context(), c, o)
	if err != nil {
		t.Fatal(err)
	}
	var doc issue.Document
	if err := update.Apply(7, &doc); err != nil {
		t.Fatal(err)
	}

	if last := doc.Ledger.Last(); last.Outcome != ledger.OutcomeDone || last.Requirement.Inputs.PR != 0 {
		t.Errorf("judgment = %+v", last)
	}
}

type mergedRun struct {
	*judgeRun
	pr *github.PR
}

func (m mergedRun) Observe(context.Context, int, string) (github.Observation, error) {
	return github.Observation{Issue: m.live, PR: m.pr}, nil
}

// The format repair starts a new session, since the judge must not argue from
// its refused answer.
func TestFormatRepairIsAskedAfresh(t *testing.T) {
	r, o := newRun(t)
	c := &jobstest.Context{Answer: jobstest.Replies(`{"action":"approve"}`, approval)}

	got := r.run(t, c, o)

	if len(c.Turns) != 2 || c.Turns[1].Session != "" || got.Requirement.Answer == nil {
		t.Errorf("turns = %+v, judgment = %+v", c.Turns, got)
	}
}
