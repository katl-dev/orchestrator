package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Rejects making label maintenance depend on keeping an issue selected for
// delivery, or using a label-only pass to work an unselected or excluded issue.
func TestMirrorLabelsAfterDeselection(t *testing.T) {
	for _, tc := range []struct {
		name, kind, removed string
		deselect            func(*fixture)
	}{
		{
			"design loses priority",
			"kind/design",
			"priority/p1",
			func(f *fixture) {
				f.edit(func(st *githubtest.State) { st.Issue.FieldValues = nil })
			},
		},
		{
			"task loses selection label",
			issue.LabelTask,
			issue.LabelTask,
			func(f *fixture) {
				f.removeLabel(issue.LabelTask)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := priorityFixture(t, tc.kind, "area/x")
			f.addOpenPR()
			f.edit(func(st *githubtest.State) {
				st.CIStatus = "in_progress"
				st.Issue.FieldValues = githubtest.PriorityValue("p1")
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			reconcile := func() {
				t.Helper()
				n := nextPriorityIssue(t, ctx, f.s)
				if n != 7 {
					t.Fatalf("queued #%d, want #7", n)
				}
				if err := f.reconcileQueued(ctx, n); err != nil {
					t.Fatal(err)
				}
			}
			pass := func(selected bool) {
				t.Helper()
				f.s.resync(ctx)
				if f.s.poll.selected[7] != selected {
					t.Fatalf("selected = %t, want %t", f.s.poll.selected[7], selected)
				}
				reconcile()
			}
			pass(true)
			if !f.state().PR.HasLabel(tc.removed) {
				t.Fatalf("first pass did not mirror %q", tc.removed)
			}
			tc.deselect(f)
			before := len(f.state().Writes)
			pass(false)
			if f.state().PR.HasLabel(tc.removed) {
				t.Fatalf("deselected issue kept %q", tc.removed)
			}
			if writes := f.state().Writes[before:]; len(writes) != 1 || !strings.HasPrefix(writes[0], "DELETE issues/70/labels/") {
				t.Fatalf("label-only pass wrote %v", writes)
			}

			// An explicit exclusion still stops all work, even if the PR
			// needs a further label repair and was already queued.
			f.removeLabel("area/x")
			f.s.resync(ctx)
			f.edit(func(st *githubtest.State) {
				st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kindling/skip"})
			})
			reconcile()
			f.s.resync(ctx)
			if f.s.queueLen() != 0 || !f.state().PR.HasLabel("area/x") || len(f.state().Writes) != before+1 {
				t.Fatalf("excluded issue was worked: %v", f.state().Writes[before:])
			}
		})
	}
}

// Reject a label-only pass that ignores the hold on a recorded closed PR.
func TestMirrorLabelsAfterDeselectionRespectsRecordedHold(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask, "area/x")
	f.addOpenPR()
	f.edit(func(st *githubtest.State) { st.AddPRLabel(issue.LabelActionNeeded, "a") })
	f.must()
	f.closePR()
	f.edit(func(st *githubtest.State) {
		st.OtherPRs = []github.PR{*st.PR}
		st.PR = githubtest.OpenPR(st.PR.Head.SHA, true)
		st.PR.Number, st.PR.Head.Ref = 71, issue.BranchName(7)
	})
	f.removeLabel(issue.LabelTask)
	f.drain()
	ctx := context.Background()
	f.s.resync(ctx)
	if f.s.poll.selected[7] || !f.s.queued(7) {
		t.Fatalf("expected a label-only pass for the unselected issue: %v", f.s.poll.selected)
	}
	before := len(f.state().Writes)
	if err := f.reconcileQueued(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if writes := f.state().Writes[before:]; len(writes) != 0 {
		t.Fatalf("label-only pass wrote %v while the hold remained", writes)
	}
}
