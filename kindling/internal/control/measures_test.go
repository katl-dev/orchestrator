package control

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// A resumed fix spends rounds and can pass its first check without starting
// a new session. Non-implementer turns contribute only their spend.
func TestMeasureMergedWork(t *testing.T) {
	got := measure(map[int]Ledger{7: {Attempts: []Attempt{
		{Role: config.RoleImplementer, Outcome: outcomeDone, Rounds: 2, Cost: 3},
		{Role: config.RoleImplementer, Outcome: outcomeDone, Rounds: 1, Resumed: true, Cost: 1},
		{Role: config.RoleReviewer, Outcome: outcomeApprove, Cost: 2},
	}}})
	want := Measures{Merged: 1, Cost: 6, ReachedCheck: 2, PassedFirst: 1, Rounds: 3, FreshStarts: 1}
	if got != want {
		t.Errorf("measures = %+v, want %+v", got, want)
	}
}
