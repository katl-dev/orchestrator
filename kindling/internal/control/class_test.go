package control

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// Reject charging or resetting the architecture refusal limit, or escalating
// the scout profile, for rows that reuse the architecture role outside judging.
func TestArchitectureCountClass(t *testing.T) {
	refused := failedRow(config.RoleArchitecture, "", withHead("h1"))
	refused.PlanStarted = planStarted
	refused.Refused = true
	nit := refused
	nit.Nit = true
	closure := refused
	closure.ClosureFor = planStarted
	stopped := refused
	stopped.Outcome = issue.OutcomeStopped
	stopped.Need = nil
	scout := doneRow(config.RoleScout, withHead("h1"))
	scout.PlanStarted = planStarted
	s := &Kindling{cfg: holding(&config.Config{Roles: map[string]config.RoleSpec{
		config.RoleScout: {Profiles: []string{"one/a/low", "two/b/low"}},
	}})}
	for _, tc := range []struct {
		name    string
		attempt issue.Attempt
		judge   bool
		profile string
	}{
		{"judge", refused, true, "two/b/low"},
		{"nit", nit, false, "one/a/low"},
		{"closure", closure, false, "one/a/low"},
		{"operator stop", stopped, false, "one/a/low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := issue.Ledger{Attempts: slices.Repeat([]issue.Attempt{tc.attempt}, issue.MaxHarnessFailures)}
			if got := l.IncompleteArchitecture("h1", planStarted) != nil; got != tc.judge {
				t.Errorf("refusals exhaust architecture limit = %t, want %t", got, tc.judge)
			}

			more := tc.attempt
			more.Refused = false
			if more.Outcome != issue.OutcomeStopped {
				more.Outcome = issue.OutcomeMore
			}
			l.Attempts = append(slices.Repeat([]issue.Attempt{refused}, issue.MaxHarnessFailures-1), more, refused)
			wantIncomplete := !tc.judge
			if got := l.IncompleteArchitecture("h1", planStarted) != nil; got != wantIncomplete {
				t.Errorf("architecture limit after reset candidate = %t, want %t", got, wantIncomplete)
			}

			o := observed{Snapshot: issue.Snapshot{Plan: inForce, Replan: &issue.Attempt{}, Ledger: issue.Ledger{Attempts: []issue.Attempt{scout, more}}}}
			if got := (&scoutJob{cfg: s.config}).profile(o.Snapshot); got != tc.profile {
				t.Errorf("scout profile = %q, want %q", got, tc.profile)
			}
		})
	}
}
