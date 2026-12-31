package decide

import (
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/obsolete"
)

// ClosureRefusal is what follows a refusal to apply a closure: Record, when set,
// is appended to the ledger and otherwise Hold is raised. Requeue asks for
// another pass after the record.
type ClosureRefusal struct {
	Record  *ledger.Attempt
	Requeue bool
	Hold    ledger.Statement
}

// RouteClosureRefusal settles rejected for o's pending closure. refusedAgain
// says the epic split has had the same refusal before.
func RouteClosureRefusal(o Facts, rejected filing.Refusal, refusedAgain bool, now time.Time) ClosureRefusal {
	if refusedAgain {
		return ClosureRefusal{Record: &ledger.Attempt{
			Role:    ledger.RoleKindling,
			Outcome: ledger.OutcomeFilingRefused,
			Started: now,
			Detail:  rejected.Error(),
		}}
	}
	// The same condition the assessment checks takes the same route here.
	if rejected == obsolete.SourceChanged || rejected == obsolete.SourceChangedDuringTransfer {
		a := issue.RefusedDecision(rejected.Error())
		return ClosureRefusal{Record: &a, Requeue: true}
	}
	decision, assessment := o.PendingClosure()
	if assessment.Purpose == ledger.PurposeCeilingClosure || decision.Purpose == ledger.PurposeCeilingTriage {
		return ClosureRefusal{Hold: *CeilingHold(o, rejected.Error()).Statement}
	}
	return ClosureRefusal{Hold: FixedStatement(ledger.CauseTriage, rejected.Error())}
}
