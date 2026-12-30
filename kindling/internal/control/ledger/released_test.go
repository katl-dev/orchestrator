package ledger

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

func TestNeedNamedIssues(t *testing.T) {
	for _, tc := range []struct {
		name string
		need Need
		want []int
	}{
		{"summary list", Need{Summary: "Blocked by #30, #31: x"}, []int{30, 31}},
		{"issue and summary without duplicates, zero or itself", Need{Issue: 31, Summary: "Blocked by #7, #30, #31: x"}, []int{31, 30}},
		// A number that the summary mentions elsewhere is not a named blocker.
		{"other summary", Need{Summary: "Needs #30 first"}, nil},
		{"list after the prefix", Need{Summary: "Blocked by #30: see #31"}, []int{30}},
	} {
		if got := tc.need.NamedIssues(7); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestReleasedPrerequisite(t *testing.T) {
	other := &Need{Kind: NeedDesign, Summary: "Blocked by #30: x"}
	mechanical := stoppedBy(config.RoleResolver, blockedNeed)
	mechanical[0].Outcome = OutcomeNotMechanical
	for _, tc := range []struct {
		name     string
		attempts []Attempt
		want     bool
	}{
		{"planner prerequisite", stoppedBy(config.RolePlanner, blockedNeed), true},
		{"resolver prerequisite", mechanical, true},
		{"another kind of need", stoppedBy(config.RolePlanner, other), false},
		{"not the last entry", append(stoppedBy(config.RolePlanner, blockedNeed), failedRow(config.RoleImplementer, "")), false},
		{"an attempt between the stop and the hold", append([]Attempt{stoppedBy(config.RoleImplementer, blockedNeed)[0], failedRow(config.RoleImplementer, "")}, stoppedBy(config.RolePlanner, other)[1:]...), false},
	} {
		if got := (Ledger{Attempts: tc.attempts}).ReleasedPrerequisite() != nil; got != tc.want {
			t.Errorf("%s: found = %v, want %v", tc.name, got, tc.want)
		}
	}
}
