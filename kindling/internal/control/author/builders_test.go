package author_test

import (
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Deliberate duplication: kindling/internal/control/builders_test.go and
// ledger's build these same ledger rows. A test support package is worth it
// once their callers need one shape of them.

func impl(outcome, head string, cost float64) ledger.Attempt {
	return ledger.Attempt{Role: config.RoleImplementer, Profile: "claude/sonnet/medium", Outcome: outcome, Head: head, Cost: cost}
}

func implemented(head string, cost float64) ledger.Attempt {
	return impl(ledger.OutcomeDone, head, cost)
}

func failedImpl(head string, cost float64) ledger.Attempt {
	return impl(ledger.OutcomeFailed, head, cost)
}

func stoppedImpl(head string, cost float64) ledger.Attempt {
	return impl(ledger.OutcomeStopped, head, cost)
}

func reviewRow(role, verdict, head string) ledger.Attempt {
	return ledger.Attempt{Role: role, Outcome: verdict, Head: head}
}

func stoppedRow(role string, need ledger.Need) ledger.Attempt {
	a := ledger.Attempt{Role: role}
	a.Stop(need)
	return a
}
