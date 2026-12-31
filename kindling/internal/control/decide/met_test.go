package decide

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// An open PR needs triage and reopening a closed issue needs a new plan,
// even if the implementer had worked from a saved plan.
func TestDeriveMet(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pr     *github.PR
		closed bool
		want   ActionKind
	}{
		{name: "close", want: ActCloseMet},
		{name: "open PR", pr: githubtest.OpenPR("h1", true), want: ActTriage},
		{name: "reopened", closed: true, want: ActPlan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := ledger.Attempt{
				Role:    config.RoleImplementer,
				Outcome: ledger.OutcomeMet,
				Started: decidetest.PlanStarted.Add(time.Minute),
				Met:     &ledger.MetEvidence{Account: "Evidence for the criterion.", Refs: []string{"a.txt"}, Closed: tc.closed},
			}
			o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: tc.pr, Plan: decidetest.InForce, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Planned(), a}}}}
			if act := derive(o, decidetest.TriageLimits); act.Kind != tc.want {
				t.Errorf("next = %s (%s), want %s", act.Kind, act.Reason, tc.want)
			}
		})
	}
}
