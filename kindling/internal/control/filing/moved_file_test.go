package filing_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject a registration that accepts a destination while its closure is
// claimed, or that attaches to it after the claim has completed.
func TestFilingCannotAttachToClaimedEpic(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	f.edit(func(st *githubtest.State) {
		st.SubIssues = map[int][]github.Issue{20: {githubtest.SubIssue(21, "closed", "completed")}}
	})
	if claimed, err := f.store.ClaimEpic(20, 0, ""); err != nil || !claimed {
		t.Fatalf("claim = %t, %v", claimed, err)
	}
	f.reopenStore()
	d := filingtest.LeaseDraft()
	d.Parent = 20
	if _, err := f.fileDrafts(d); err == nil || isRefusal(err) || len(f.state().Writes) != 0 {
		t.Fatalf("filing did not wait for claim: %v, writes %v", err, f.state().Writes)
	}
	f.edit(func(st *githubtest.State) { st.SetIssueState(20, "closed", "completed") })
	if err := f.store.ReleaseEpic(20, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.fileDrafts(d); !isRefusal(err) || f.writes("POST issues") != 0 || f.writes("POST issues/20/sub_issues") != 0 {
		t.Fatalf("filing attached to closed epic: %v, writes %v", err, f.state().Writes)
	}
}

// Reject dropping or miskeying PR holds in the grouping request, or treating
// every delivery PR as held.
func TestFullEpicSplitHonorsDeliveryPRHold(t *testing.T) {
	f, d := fullEpic(t)
	f.edit(func(st *githubtest.State) {
		unheld := &github.PR{Number: 71, State: "open"}
		unheld.Head.Ref = issue.BranchName(1000)
		held := &github.PR{Number: 72, State: "open", Labels: []github.Label{{Name: issue.LabelActionNeeded}}}
		held.Head.Ref = issue.BranchName(1002)
		st.OtherPRs = []github.PR{*unheld, *held}
	})
	if _, err := f.fileDrafts(d); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatal(err)
	}
	p := f.splitPlan()
	if p == nil {
		t.Fatal("missing split snapshot")
	}
	for n, want := range map[int]bool{1000: true, 1002: false} {
		index := slices.IndexFunc(p.Snapshot.Members, func(m issues.SplitMember) bool { return m.Issue.Number == n })
		if index < 0 || p.Snapshot.Members[index].Movable != want {
			t.Fatalf("snapshot did not record #%d with movable=%t", n, want)
		}
	}
}

// Wrong implementations: linking the task to the new design issue, which
// releases it when the design merges and before the work is built, and filing
// the new design issue under the outer epic instead of the new one.
func TestTaskWaitsOnTheEpicNotItsDesign(t *testing.T) {
	f := newFiling(t)
	f.addEpic(40)
	f.addEpic(41)
	f.edit(func(st *githubtest.State) { st.Parent = 40 })
	epic := issue.Draft{Key: "lease-storage", Title: "Deliver durable lease storage", Kind: issue.DraftEpic, Parent: 41, Body: filingtest.FormBody("Leases survive a restart of the control plane.", "a restarted control plane reads back every lease it held.")}
	design := issue.Draft{Key: "decide-storage", Title: "Choose where leases are stored", Kind: issue.DraftDesign, ParentDraft: 1, Body: filingtest.FormBody("Decide between a file and a table for stored leases.", "the choice and its reason are in a design.")}
	task := issue.Draft{Key: "renew-leases", Title: "Renew leases before they expire", Kind: issue.DraftTask, After: []int{1}, Body: filingtest.FormBody("Extend a lease that its holder still uses.", "a used lease is extended before it expires.")}

	f.mustFile(epic, design, task)

	const e, d, tk = 100, 101, 102
	for child, parent := range map[int]int{e: 41, d: e, tk: 40} {
		if got := f.parentOf(child); got != parent {
			t.Errorf("#%d has parent %d, want %d", child, got, parent)
		}
	}
	st := f.state()
	if got := st.Edges[tk]; !slices.Equal(got, []int{e}) || len(st.Edges) != 1 {
		t.Errorf("dependency links %v, want only task #%d blocked by the epic #%d", st.Edges, tk, e)
	}
}
