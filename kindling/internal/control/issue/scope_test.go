package issue_test

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Reject a share based only on finished, successful reviews or on a partial bill.
func TestScopeChargesUseAttributedSpend(t *testing.T) {
	d := issue.Document{
		Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
			{Role: config.RoleReviewer, Cost: 9},
			{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReleased},
			{Role: config.RoleImplementer, Cost: 4},
			{Role: config.RoleScout, Outcome: ledger.OutcomeFailed, Cost: 1},
			{Role: config.RoleArchitecture, Cost: 2},
		}},
		Running: []ledger.Attempt{{Role: config.RoleChecker, Cost: 3}},
		Suspended: &issue.SuspendedJob{Attempts: []issue.SuspendedAttempt{
			{Attempt: ledger.Attempt{Role: config.RoleRechecker, Cost: 5}},
		}},
	}

	review, total := d.ScopeCharges()
	if review == nil || *review != 11 || total == nil || *total != 15 || d.RecordedSpend() != 15 {
		t.Fatalf("scope charge totals = %v, %v, want review $11 and total $15", review, total)
	}
	d.Ledger.Attempts[2].CostUnverified = true
	review, total = d.ScopeCharges()
	if review == nil || *review != 11 || total != nil {
		t.Fatalf("unverified author bill: review and total = %v, %v, want review $11 and unknown total", review, total)
	}
	d.Running[0].CostIncomplete = true
	if review, total := d.ScopeCharges(); review != nil || total != nil {
		t.Fatalf("incomplete checker bill: review and total = %v, %v, want both unknown", review, total)
	}
}
