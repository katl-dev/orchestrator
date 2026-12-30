package decide

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func TestReplanCompletionCreditsOnceAcrossReplay(t *testing.T) {
	key := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	for _, completion := range []ledger.ReplanCompletion{
		{TriageStarted: key, Blocker: 100},
		{TriageStarted: key, Blockers: []int{100}},
	} {
		entry := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReplanned, Replan: &completion}
		l := ledger.Ledger{Attempts: []ledger.Attempt{entry, entry}}
		if got := AttemptAllowance(l, config.RoleImplementer, 1, nil); got != 3 {
			t.Errorf("author allowance = %d, want 3 after replay of %+v", got, completion)
		}
		if got := AttemptAllowance(l, config.RolePlanner, 1, nil); got != 2 {
			t.Errorf("planner allowance = %d, want 2 after replay of %+v", got, completion)
		}
	}
}
