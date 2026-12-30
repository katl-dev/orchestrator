package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// A judge's failures must reach the risky-change reviewer instead of stopping
// the issue, alone or beside one failure of another role.
func TestJudgeFailuresDoNotStopTheIssue(t *testing.T) {
	failed := decidetest.FailedRow(config.RoleRiskJudge, "", decidetest.WithHead("h1"))
	reviewer := decidetest.FailedRow(config.RoleRiskyReviewer, "", decidetest.WithHead("h1"))
	for name, history := range map[string][]ledger.Attempt{
		"judge only":              {failed, failed},
		"judge then one reviewer": {failed, failed, reviewer},
	} {
		o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("h1", false), CI: issue.CISuccess, Ledger: ledger.Ledger{Attempts: history}}}
		o.Risk.Judged, o.RiskUnjudged = o.Ledger.JudgedRisk("h1", o.PlanScope())
		if got := derive(o, decidetest.Limits); got.Kind != ActReview || o.ReviewRole() != config.RoleRiskyReviewer {
			t.Errorf("%s: %v (%s) by %s, want a risky-change review", name, got.Kind, got.Reason, o.ReviewRole())
		}
	}
	o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("h1", false), CI: issue.CISuccess, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{reviewer, failed, reviewer}}}}
	if got := derive(o, decidetest.Limits); got.Kind != ActEscalate {
		t.Errorf("two reviewer failures around a judge's: %v, want escalate", got.Kind)
	}
}
