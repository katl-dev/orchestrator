package status

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// A resumed fix spends rounds and can pass its first check without starting
// a new session. Non-implementer turns contribute only their spend.
func TestMeasureMergedWork(t *testing.T) {
	got := Measure(map[int]ledger.Ledger{7: {Attempts: []ledger.Attempt{
		{Role: config.RoleImplementer, Outcome: ledger.OutcomeDone, Cost: 3, Rounds: 2},
		{Role: config.RoleImplementer, Outcome: ledger.OutcomeDone, Cost: 1, Rounds: 1, Resumed: true},
		{Role: config.RoleReviewer, Outcome: ledger.OutcomeApprove, Cost: 2},
	}}})
	want := Measures{Merged: 1, Cost: 6, ReachedCheck: 2, PassedFirst: 1, Rounds: 3, FreshStarts: 1}
	if got != want {
		t.Errorf("measures = %+v, want %+v", got, want)
	}
}
