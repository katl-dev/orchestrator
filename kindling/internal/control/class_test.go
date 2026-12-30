package control

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Reject charging or resetting the architecture refusal limit for rows that reuse the architecture role outside judging.
func TestArchitectureCountClass(t *testing.T) {
	refused := failedRow(config.RoleArchitecture, "", withHead("h1"))
	refused.PlanStarted = planStarted
	refused.Refused = true
	nit := refused
	nit.Nit = true
	closure := refused
	closure.ClosureFor = planStarted
	stopped := refused
	stopped.Outcome = ledger.OutcomeStopped
	stopped.Need = nil
	for _, tc := range []struct {
		name    string
		attempt ledger.Attempt
		judge   bool
	}{
		{"judge", refused, true},
		{"nit", nit, false},
		{"closure", closure, false},
		{"operator stop", stopped, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := ledger.Ledger{Attempts: slices.Repeat([]ledger.Attempt{tc.attempt}, ledger.MaxHarnessFailures)}
			if got := l.IncompleteArchitecture("h1", planStarted) != nil; got != tc.judge {
				t.Errorf("refusals exhaust architecture limit = %t, want %t", got, tc.judge)
			}

			more := tc.attempt
			more.Refused = false
			if more.Outcome != ledger.OutcomeStopped {
				more.Outcome = ledger.OutcomeMore
			}
			l.Attempts = append(slices.Repeat([]ledger.Attempt{refused}, ledger.MaxHarnessFailures-1), more, refused)
			wantIncomplete := !tc.judge
			if got := l.IncompleteArchitecture("h1", planStarted) != nil; got != wantIncomplete {
				t.Errorf("architecture limit after reset candidate = %t, want %t", got, wantIncomplete)
			}
		})
	}
}
