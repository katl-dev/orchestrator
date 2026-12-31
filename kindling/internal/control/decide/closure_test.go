package decide

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/obsolete"
)

// Rejects holding an issue whose source changed, which is assessed again, and
// repeating a refusal the epic split has had before.
func TestRouteClosureRefusal(t *testing.T) {
	o := Facts{Snapshot: issue.Snapshot{
		Issue: decidetest.OpenIssue(),
		Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
			decidetest.TriageRow(ledger.Triage{Action: ledger.TriageClose}),
		}},
	}}
	changed := RouteClosureRefusal(o, obsolete.SourceChanged, false, time.Time{})
	if changed.Record == nil || !changed.Requeue {
		t.Errorf("changed source = %+v, want a record and another pass", changed)
	}
	repeated := RouteClosureRefusal(o, obsolete.SourceChanged, true, time.Time{})
	if repeated.Record == nil || repeated.Record.Outcome != ledger.OutcomeFilingRefused || repeated.Requeue {
		t.Errorf("repeated refusal = %+v, want it recorded without another pass", repeated)
	}
}
