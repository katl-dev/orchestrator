package decide

import (
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// PlanStopAttempt is the entry that gives an unplanned issue one plan in place of
// triage. It is its own replan decision: ledger.replan finds it, and the
// existing replan steps then run the planner and deliver the plan on the kept
// pull request or from the default branch. The entry names its own start as the
// decision it completes, and planFirst finds no second entry eligible once one
// exists.
func PlanStopAttempt(o Facts, act Action, started time.Time) ledger.Attempt {
	t := ledger.Triage{Action: ledger.TriageRedo, Reason: act.Reason}
	target := &ledger.TriageTarget{Stop: act.Reason}
	if o.PR != nil && o.PR.State == "open" {
		t.PRDisposition = ledger.PrKeep
		target.PR, target.Head = o.PR.Number, o.PR.Head.SHA
	}
	return ledger.Attempt{
		Role:         ledger.RoleKindling,
		Outcome:      ledger.OutcomeReplanned,
		Detail:       "one plan before triage: " + act.Reason,
		Started:      started,
		Triage:       &t,
		TriageTarget: target,
		Replan:       &ledger.ReplanCompletion{TriageStarted: started},
	}
}
