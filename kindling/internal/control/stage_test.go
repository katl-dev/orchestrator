package control

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/prlabels"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// A generic wait label would hide the difference between CI and a prerequisite.
func TestPRStage(t *testing.T) {
	for _, tt := range []struct {
		want string
		o    observe.Observation
	}{
		{"Running CI", observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{CI: issue.CIPending}, BlockedBy: []int{9}}}},
		{"Blocked", observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{CI: issue.CIPending, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.KindlingRow(ledger.OutcomeDeferred)}}}, BlockedBy: []int{9}}}},
		{"Resolving conflicts", observe.Observation{Facts: decide.Facts{Conflict: true}}},
		{"Review", observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{CI: issue.CISuccess}}}},
		{"Fixing findings", rejected(decidetest.InForce, decidetest.Reviewed(ledger.OutcomeChanges))},
	} {
		o := tt.o
		o.Issue = decidetest.OpenIssue()
		o.PR = githubtest.OpenPR("h1", true)
		a := derive(o, decidetest.Limits)
		if got := prStage(o, a); got != tt.want {
			t.Errorf("%s: got %q, want %q", a.Reason, got, tt.want)
		}
	}
}

// Replacing the entire label set would silently release holds and erase
// labels the maintainer added. A stale stage must never authorise a merge.
func TestPRStageReconciles(t *testing.T) {
	f, _ := waitingPR(t)
	const approval = "kindling/status/Needs approval"
	if f.state().RepositoryLabels[approval] != "d1242f" || !f.state().PR.HasLabel(approval) {
		t.Fatalf("approval stage missing: %v", f.prLabels())
	}

	f.edit(func(st *githubtest.State) {
		st.PR.Labels = append(st.PR.Labels, github.Label{Name: "keep"}, github.Label{Name: "kindling/status/Ready to merge"})
	})
	f.must()
	if githubtest.MergeRequested(f.state()) || !slices.Equal(f.prLabels(), []string{prlabels.MaintainerMerge, approval, "keep"}) {
		t.Fatalf("after repair: %v", f.prLabels())
	}
	writes := len(f.state().Writes)
	f.must()
	if len(f.state().Writes) != writes {
		t.Fatalf("repeated writes: %v", f.state().Writes[writes:])
	}

	f.edit(func(st *githubtest.State) {
		st.PR.Labels = append(st.PR.Labels, github.Label{Name: issue.LabelActionNeeded})
	})
	f.must()
	if !slices.Equal(f.prLabels(), []string{prlabels.MaintainerMerge, "keep", issue.LabelActionNeeded}) {
		t.Fatalf("held: %v", f.prLabels())
	}
}

func TestStageWriteFailureDoesNotPreventMerge(t *testing.T) {
	f := newFixture(t)
	f.approvedPR(write(t, "docs/a.md"))
	f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/70/labels" })
	f.must()
	if st := f.state(); st.FailOn != "" || !githubtest.MergeRequested(st) {
		t.Fatalf("writes: %v", st.Writes)
	}
}
