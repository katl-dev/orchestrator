package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// A stop that resets the failure streak would send the issue back to a role.
func TestOperatorStopPreservesHarnessFailureStreak(t *testing.T) {
	o := Facts{
		Snapshot: issue.Snapshot{
			Issue: decidetest.OpenIssue(),
			Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
				decidetest.FailedRow(config.RoleImplementer, ""),
				decidetest.OperatorStoppedRow(config.RoleImplementer),
				decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeTimeout),
			}},
		},
	}
	act := derive(o, decidetest.TriageLimits)
	if act.Kind != ActEscalate || act.Statement.Cause != ledger.CauseHarness {
		t.Fatalf("failure, stop, failure gave %+v, want a harness-failure hold", act)
	}
}
