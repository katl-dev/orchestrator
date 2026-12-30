package ledger

import (
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// Only a completed decision of the triager in the current window can earn
// credit. Legacy records need an unambiguous part, and replay counts once.
func TestSplitPartCandidates(t *testing.T) {
	started := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	var ledger Ledger
	add := func(role, action string, completion *ReplanCompletion) {
		started = started.Add(time.Second)
		ledger.Attempts = append(ledger.Attempts, doneRow(role, withStarted(started), func(a *Attempt) { a.Triage = &Triage{Action: action} }))
		if completion != nil {
			completion.TriageStarted = started
			a := Attempt{Role: RoleKindling, Outcome: OutcomeReplanned, Replan: completion}
			ledger.Attempts = append(ledger.Attempts, a, a)
		}
	}
	add(config.RoleTriager, TriageSplit, &ReplanCompletion{SplitPart: 1})
	ledger.Attempts = append(ledger.Attempts, endedRow("", OutcomeReleased))
	add(config.RoleTriager, TriageSplit, &ReplanCompletion{})
	add(config.RoleTriager, TriageSplit, &ReplanCompletion{Blockers: []int{2, 3}})
	add(config.RoleTriager, TriageSplit, nil)
	add(config.RoleDiagnoser, TriageSplit, &ReplanCompletion{SplitPart: 4})
	add(RoleKindling, TriageSplit, &ReplanCompletion{SplitPart: 5})
	add(config.RoleTriager, TriageSplit, &ReplanCompletion{SplitPart: 6})
	if got := ledger.SplitParts(); !slices.Equal(got, []int{6}) {
		t.Fatalf("split parts = %v, want only the completed split of the triager in the current window", got)
	}
}
