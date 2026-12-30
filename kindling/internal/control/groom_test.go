package control

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// A full dependant must keep waiting on the spike. Releasing its hold
// starts a new investigation even when the dependant has room again.
func TestGroomDependencyCapacity(t *testing.T) {
	for _, slotFreed := range []bool{false, true} {
		name := "still full"
		if slotFreed {
			name = "slot freed"
		}
		t.Run(name, func(t *testing.T) { testGroomDependencyCapacity(t, slotFreed) })
	}
}

func testGroomDependencyCapacity(t *testing.T, slotFreed bool) {
	f := newFiling(t, "kind/spike")
	f.add(github.Issue{Number: 10, Title: "Waiting issue"})
	f.fillBlockers(10, 16)
	pr := githubtest.OpenPR("report-head", true)
	pr.Merged, pr.State, pr.Head.Ref = true, "closed", issue.BranchName(7)
	f.edit(func(st *githubtest.State) {
		st.Edges[10] = append(st.Edges[10], 7)
		st.PR = pr
	})
	a := decidetest.DoneRow(config.RoleInvestigator, decidetest.WithHead(pr.Head.SHA))
	a.Answer, a.Report = "answered", "docs/spikes/7-registry.md"
	a.Followups, a.Dependants = spikeFollowups()[:1], []int{10}
	f.record(a)
	f.must()
	assertHeld(t, f)
	held := f.document().Ledger.Last()
	if held.Outcome != ledger.OutcomeEscalated || held.Statement == nil || held.Statement.Cause != ledger.CauseSpike ||
		len(f.statements()) != 1 || f.writes("POST issues/10/dependencies/blocked_by") != 0 {
		t.Fatalf("expected a spike hold without writing the refused link: last = %+v, statements = %v, writes = %v", held, f.statements(), f.state().Writes)
	}
	attemptsBeforeRelease := len(f.ledger())
	filedBeforeRelease := f.writes("POST issues")
	wantBlockers := 100
	if slotFreed {
		f.edit(func(st *githubtest.State) { st.Edges[10] = st.Edges[10][1:] })
		wantBlockers--
	}
	f.removeLabel(issue.LabelActionNeeded)
	f.must()
	f.reopenStore()
	f.must()
	f.must()
	requireNext(t, f, decide.ActImplement)
	for _, a := range f.ledger()[attemptsBeforeRelease:] {
		if a.Outcome == ledger.OutcomeFilingRefused || a.Outcome == ledger.OutcomeGroomed {
			t.Fatalf("grooming outcome after release: %+v", a)
		}
	}
	st := f.state()
	if st.Issue.State != "open" || len(st.Edges[10]) != wantBlockers || !slices.Contains(st.Edges[10], 7) ||
		f.writes("POST issues/10/dependencies/blocked_by") != 0 || len(f.statements()) != 1 ||
		f.writes("POST issues") != filedBeforeRelease {
		t.Fatalf("release lost the wait or repeated grooming: blockers = %v, statements = %v, writes = %v", st.Edges[10], f.statements(), st.Writes)
	}
	assertNotHeld(t, f)
}
