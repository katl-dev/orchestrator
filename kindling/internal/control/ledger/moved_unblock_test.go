package ledger

import (
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// Records written before SplitPart name the part by their one blocker.
func TestSplitPartsReadsLegacyRecords(t *testing.T) {
	for name, completion := range map[string]ReplanCompletion{
		"singular blocker": {Blocker: 30},
		"blocker list":     {Blockers: []int{30}},
	} {
		started := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
		completion.TriageStarted = started
		l := Ledger{Attempts: []Attempt{
			doneRow(config.RoleTriager, withStarted(started), func(a *Attempt) { a.Triage = &Triage{Action: TriageSplit} }),
			{Role: RoleKindling, Outcome: OutcomeReplanned, Replan: &completion},
		}}

		if got := l.SplitParts(); !slices.Equal(got, []int{30}) {
			t.Errorf("%s: split parts = %v", name, got)
		}
	}
}
