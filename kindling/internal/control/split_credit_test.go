package control

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func splitResults(t *testing.T, count int) []string {
	t.Helper()
	var results []string
	for range count {
		results = append(results, splitPlanResult(t), triageResult(t, ledger.TriageSplit, ""))
	}
	return results
}

func splitPlanResult(t *testing.T) string {
	t.Helper()
	return marshal(t, plannerResult{Status: "stopped", Need: plannerSplitNeed()})
}

func splitTriageStep(f *fixture, final bool) {
	f.t.Helper()
	f.replanStep(decide.ActTriage)
	l := f.document().Ledger
	if got := l.Last(); got.Role != config.RoleTriager || got.Final != final {
		f.t.Fatalf("triage entry = %+v, want final = %v", got, final)
	}
}

func applySplit(f *fixture) int {
	f.t.Helper()
	f.replanStep(decide.ActPlan)
	splitTriageStep(f, false)
	count := len(f.created())
	f.replanStep(decide.ActUnblock)
	parts := f.created()
	if len(parts) != count+1 {
		f.t.Fatalf("filed %d issues, want %d", len(parts), count+1)
	}
	return parts[count].Number
}

func closeSplitPart(f *fixture, part int, reason string) {
	f.edit(func(st *githubtest.State) {
		st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "closed", reason })
	})
}

// A part that lands restores the triage that split it, so a third planner split
// needs no maintainer.
func TestLandedSplitsAllowThirdPlannerSplit(t *testing.T) {
	f, h := replanFixture(t, splitResults(t, 3))
	for range 2 {
		closeSplitPart(f, applySplit(f), "completed")
	}

	applySplit(f)
	f.replanStep(decide.ActWait)

	st, parts := f.state(), f.created()
	if len(h.specs) != 6 || len(parts) != 3 || !slices.Contains(st.Edges[7], parts[2].Number) {
		t.Fatalf("calls %d, filed %v, blockers %v", len(h.specs), parts, st.Edges[7])
	}
	assertNotHeld(t, f)
}
