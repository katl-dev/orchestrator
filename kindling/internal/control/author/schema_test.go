package author

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func spikeFollowups() []ledger.Followup {
	return []ledger.Followup{
		{Key: "measure-cache", Kind: issue.DraftTask, Title: "Measure registry cache eviction", Body: "**Done when:** The cache reports an eviction count.", Blocks: []int{10}},
		{Key: "state-retention", Kind: issue.DraftDesign, Title: "Define retention for journey logs", Body: "**Done when:** The design states how long logs are kept."},
	}
}

// Reject follow-ups outside the brief, forwards or zero positions, malformed
// Done-when lines, results over their bounds, and recursive filed spikes.
func TestValidateSpikeFollowups(t *testing.T) {
	for _, tc := range []struct {
		name, problem string
		spawned       bool
		edit          func([]ledger.Followup) []ledger.Followup
	}{
		{"unknown dependant", "#11", false, func(f []ledger.Followup) []ledger.Followup { f[0].Blocks = []int{11}; return f }},
		{"own position", "position 2", false, func(f []ledger.Followup) []ledger.Followup { f[1].After = []int{2}; return f }},
		{"zero position", "position 0", false, func(f []ledger.Followup) []ledger.Followup { f[1].After = []int{0}; return f }},
		{"earlier position", "", false, func(f []ledger.Followup) []ledger.Followup { f[1].After = []int{1}; return f }},
		{"missing criterion", issue.DoneWhenHeading, false, func(f []ledger.Followup) []ledger.Followup { f[0].Body = "No criterion."; return f }},
		{"six entries", "at most five", false, func(f []ledger.Followup) []ledger.Followup { return append(f, f[0], f[0], f[0], f[0]) }},
		{"long title", "120 characters", false, func(f []ledger.Followup) []ledger.Followup { f[0].Title = strings.Repeat("é", 121); return f }},
		{"filed spike", "another spike", true, func(f []ledger.Followup) []ledger.Followup { f[0].Kind = issue.DraftSpike; return f }},
		{"maintainer spike", "", false, func(f []ledger.Followup) []ledger.Followup { f[0].Kind = issue.DraftSpike; return f }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := validateFollowups(tc.spawned, []int{10}, tc.edit(spikeFollowups()))
			if tc.problem == "" {
				if len(got) != 0 {
					t.Fatalf("follow-ups refused: %v", got)
				}
			} else if len(got) != 1 || !strings.Contains(got[0], tc.problem) {
				t.Errorf("problems = %v, want %q", got, tc.problem)
			}
		})
	}
}
