package decide

import (
	"fmt"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func TestResolverPrerequisiteLinkLimitAcrossHeads(t *testing.T) {
	l := ledger.Ledger{}
	for i := range decidetest.Limits.Attempts + 1 {
		need := decidetest.PrerequisiteNeed(30 + i)
		l.Attempts = append(l.Attempts, decidetest.EndedRow(config.RoleResolver, ledger.OutcomeNotMechanical, decidetest.WithFrom(fmt.Sprint(i)), func(a *ledger.Attempt) { a.Need = &need }))
		o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: l, PR: githubtest.OpenPR(fmt.Sprint(i), true)}, Conflict: true}
		next := derive(o, decidetest.Limits)
		if i == decidetest.Limits.Attempts {
			if next.Kind != ActRebase || !next.Escalated {
				t.Fatalf("at the bound, next = %+v, want the author rebase", next)
			}
			break
		}
		if next.Kind != ActUnblock {
			t.Fatalf("before the bound, next = %+v, want to link the prerequisite", next)
		}
		l.Attempts = append(l.Attempts, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{30 + i}})
	}
}
