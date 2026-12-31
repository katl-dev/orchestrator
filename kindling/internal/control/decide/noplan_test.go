package decide

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// An unplanned issue gets one plan for each stop that means it did not
// converge. Each case also names the stop that must still go to triage or the
// maintainer, so an implementation that plans every stop fails.
func TestUnplannedStopsGoToOnePlan(t *testing.T) {
	impl1 := decidetest.Implemented("h1", 1)
	prerequisite := decidetest.AttemptRow(config.RoleImplementer)
	prerequisite.Stop(ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "needs x", What: "x", Why: "y"})
	design := decidetest.AttemptRow(config.RoleImplementer)
	design.Stop(ledger.Need{Kind: ledger.NeedDesign, Summary: "needs a design", What: "x", Why: "y"})
	maintainer := decidetest.AttemptRow(config.RoleImplementer)
	maintainer.Stop(ledger.Need{Kind: ledger.NeedMaintainer, Summary: "needs you", What: "x", Why: "y", Do: "act", Category: "access"})
	plannerSpent := []ledger.Attempt{decidetest.FailedRow(config.RolePlanner, ""), decidetest.FailedRow(config.RolePlanner, ""), decidetest.FailedRow(config.RolePlanner, "")}
	implFailed := []ledger.Attempt{decidetest.FailedRow(config.RoleImplementer, ""), decidetest.FailedRow(config.RoleImplementer, "")}
	pushFailed := []ledger.Attempt{decidetest.Impl(ledger.OutcomePushFailed, "", 1), decidetest.Impl(ledger.OutcomePushFailed, "", 1)}

	for _, tt := range []struct {
		name string
		o    Facts
		want ActionKind
	}{
		{"handover suggests design", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.HandoverStop("design")}}}}, ActPlanStop},
		{"handover suggests split", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.HandoverStop("split")}}}}, ActPlanStop},
		// Without a pull request only a no-plan issue reaches the implementer unplanned.
		{
			"spent attempts",
			Facts{
				Snapshot: issue.Snapshot{
					Issue: decidetest.OpenIssue(),
					Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
						decidetest.Impl(ledger.OutcomeChecksFailed, "", 1),
						decidetest.Impl(ledger.OutcomeNoProgress, "", 1),
						decidetest.Impl(ledger.OutcomeChecksFailed, "", 1),
					}},
				},
				NoPlan: true,
			},
			ActPlanStop,
		},
		{"review rounds", rejected(nil, impl1, decidetest.Reviewed(ledger.OutcomeChanges), impl1, decidetest.Reviewed(ledger.OutcomeChanges), impl1, decidetest.Reviewed(ledger.OutcomeChanges)), ActPlanStop},
		{"review asks for a design", rejected(nil, impl1, decidetest.Reviewed(ledger.OutcomeDesign)), ActPlanStop},

		{"the same handover on a planned issue", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Planned(), decidetest.HandoverStop("design")}}}}, ActTriage},
		{"the same rounds on a planned issue", rejected(decidetest.InForce, impl1, decidetest.Reviewed(ledger.OutcomeChanges), impl1, decidetest.Reviewed(ledger.OutcomeChanges), impl1, decidetest.Reviewed(ledger.OutcomeChanges)), ActTriage},
		{"the same design review on a planned issue", rejected(decidetest.InForce, impl1, decidetest.Reviewed(ledger.OutcomeDesign)), ActTriage},
		{"prerequisite", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{prerequisite}}}}, ActTriage},
		{"design need", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{design}}}}, ActTriage},
		{"maintainer need", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{maintainer}}}}, ActEscalate},
		{"harness failures", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: implFailed}}}, ActEscalate},
		{"push failures", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: pushFailed}}}, ActEscalate},
		{"a planner that spent its attempts", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: append(slices.Clone(plannerSpent), decidetest.HandoverStop("design"))}}}, ActTriage},
		{
			"a design issue",
			Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					Author: config.RoleDesigner,
					Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
						decidetest.EndedRow(config.RoleDesigner, ledger.OutcomeChecksFailed),
						decidetest.EndedRow(config.RoleDesigner, ledger.OutcomeChecksFailed),
						decidetest.EndedRow(config.RoleDesigner, ledger.OutcomeChecksFailed),
					}},
				},
			},
			ActTriage,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := derive(tt.o, decidetest.TriageLimits); got.Kind != tt.want {
				t.Errorf("derive = %s (%s), want %s", got.Kind, got.Reason, tt.want)
			}
		})
	}
}
