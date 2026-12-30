package ledger

import (
	"encoding/json"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/roles"
)

// A missing account in an old ledger must decode and never revive an account
// from an earlier head. Unsuccessful attempts cannot replace a delivered one.
func TestLegacyImplementerDecisionAccount(t *testing.T) {
	var legacy Attempt
	if err := json.Unmarshal([]byte(`{"role":"implementer","outcome":"done","head":"legacy"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	l := Ledger{Attempts: []Attempt{
		{Role: config.RoleImplementer, Outcome: OutcomeDone, Head: "old", Decisions: []roles.DecisionGroup{{Decision: "Superseded account"}}},
		legacy,
		{Role: config.RoleImplementer, Outcome: OutcomeFailed, Head: "legacy", Decisions: []roles.DecisionGroup{{Decision: "Failed account"}}},
		{Role: RoleKindling, Outcome: OutcomeRebased, From: "legacy", Head: "rebased"},
	}}
	if author := l.Author("rebased", config.RoleImplementer); author == nil || author.Head != "legacy" {
		t.Fatalf("legacy author = %+v", author)
	}
	if got := l.AuthorDecisions("rebased"); got != nil {
		t.Fatalf("legacy decisions = %+v, want nil", got)
	}
}
