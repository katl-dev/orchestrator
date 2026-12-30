package ledger

import (
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

const (
	OutcomeRisky    = "risky"    // risk judge: the change needs the risky-change reviewer
	OutcomeOrdinary = "ordinary" // risk judge: the ordinary reviewer is enough
	OutcomeLowRisk  = "low_risk" // risky-change reviewer: handed the change to the ordinary reviewer unreviewed
)

// JudgedRisk reads the judge's standing verdict on head in one plan's scope. A
// risky verdict survives later changes to the diff until the risky-change
// reviewer returns the change as low risk. That return and an ordinary verdict
// hold only while the change is kept, so a new change is unjudged. A judge that
// keeps failing on a change leaves it marked, because a missed mark costs more
// than a needless one.
//
// The scope is the plan's and not the current allowance's, so that a release
// does not drop a mark while the reviews it selected are still in force.
func (l Ledger) JudgedRisk(head string, scope time.Time) (mark *Attempt, unjudged bool) {
	unjudged = true
	failures := 0
	for i := range l.Attempts {
		a := &l.Attempts[i]
		if !a.PlanStarted.Equal(scope) {
			continue
		}
		switch {
		case a.Role == config.RoleRiskJudge && a.Outcome == OutcomeRisky:
			mark, unjudged, failures = a, false, 0
		case a.Role == config.RoleRiskJudge && a.Outcome == OutcomeOrdinary,
			a.Role == config.RoleRiskyReviewer && a.Outcome == OutcomeLowRisk:
			mark, unjudged, failures = nil, !l.KeptChange(head, a.Head), 0
		case a.Role == config.RoleRiskJudge && HarnessFailure(a.Outcome) && a.Class().Active(KindJudge) && l.KeptChange(head, a.Head):
			if failures++; unjudged && failures >= MaxHarnessFailures {
				mark, unjudged = a, false
			}
		}
	}
	return mark, unjudged
}
