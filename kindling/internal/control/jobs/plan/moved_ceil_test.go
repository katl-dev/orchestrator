package plan

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/roles"
)

// Rejects a remainder plan that does not exclude the moved outcome, a
// comparison that only trims the planner's echo, and storing that echo in place
// of the recorded outcome.
func TestCeilingRemainderPlan(t *testing.T) {
	const moved = "The parser recognizes `<!--` and `@lease`."
	const wrapped = "The parser recognizes\n  `<!--` and `@lease`."
	for _, tc := range []struct {
		name, echo string
		done       bool
	}{
		{name: "rewrapped outcome", echo: moved, done: true},
		{name: "stale plan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(Result{DecisionOwners: roles.DecisionOwners{Change: new(roles.MechanicalChange), Owners: []roles.OwnerRow{}}, Status: "plan", Plan: "Extend the queue.", ExcludedOutcome: tc.echo})
			if err != nil {
				t.Fatal(err)
			}
			c := &jobstest.Context{Answer: func(*ledger.Attempt, jobs.Turn) (jobs.Reply, error) {
				return jobs.Reply{Result: raw, Session: "s1"}, nil
			}}
			cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RolePlanner: {Profiles: []string{"two/c/low"}}}}
			j := New(func() *config.Config { return cfg }, func() string { return "main" }, nil, fakeHead{}, fakeText{}, nil)
			completion := ledger.Attempt{
				Role:    ledger.RoleKindling,
				Outcome: ledger.OutcomeReplanned,
				Purpose: ledger.PurposeCeilingTriage,
				Replan:  &ledger.ReplanCompletion{SplitPart: 8},
			}
			o := issue.Snapshot{
				Issue:  github.Issue{Number: 7, State: "open"},
				Ledger: ledger.Ledger{Attempts: []ledger.Attempt{completion}},
				Replan: &ledger.Attempt{Triage: &ledger.Triage{Action: ledger.TriageSplit, MovedOutcome: wrapped}, TriageTarget: &ledger.TriageTarget{}},
			}

			update, err := j.Run(t.Context(), c, o)
			if err != nil {
				t.Fatal(err)
			}
			var doc issue.Document
			if err := update.Apply(7, &doc); err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(c.Turns[0].Text, "excluded_outcome") || !strings.Contains(c.Turns[0].Text, wrapped) {
				t.Errorf("brief does not ask for the exclusion:\n%s", c.Turns[0].Text)
			}
			last, plan := doc.Ledger.Last(), doc.LatestPlan()
			if last.Purpose != ledger.PurposeCeilingRemainder {
				t.Errorf("purpose = %q", last.Purpose)
			}
			if !tc.done {
				if last.Outcome != ledger.OutcomeFailed || plan != nil {
					t.Fatalf("attempt %+v, plan %+v, want the plan refused", last, plan)
				}
				return
			}
			if last.Outcome != ledger.OutcomeDone || plan == nil || plan.ExcludedOutcome != wrapped {
				t.Fatalf("attempt %+v, plan %+v, want the recorded outcome stored", last, plan)
			}
		})
	}
}
