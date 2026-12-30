package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Reject treating a second refused result like any other failed review.
func TestTwoRefusedReviewsHold(t *testing.T) {
	refused := ledger.Attempt{Role: config.RoleReviewer, Outcome: ledger.OutcomeFailed, Refused: true, Head: "head"}
	o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{refused, refused}}}}

	if act := derive(o, decidetest.Limits); act.Kind != ActEscalate || act.Statement.Cause != ledger.CauseRefused {
		t.Errorf("a second refusal gave %+v, want a hold for the refused result", act)
	}
}
