package control

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject copying arbitrary labels, using inherited priority, and treating a
// matching label already on the PR as a copy owned by kindling.
func TestMirrorLabels(t *testing.T) {
	f := newFixture(t, issue.LabelTask, issue.LabelBug, "area/x", "area/y", issue.LabelNoPlan, "kindling/skip", "kind/other", "priority/p3")
	f.addOpenPR()
	f.edit(func(st *githubtest.State) {
		st.CIStatus = "in_progress"
		st.Issue.FieldValues = githubtest.PriorityValue("p1")
		st.PR.Labels = labelsNamed("area/y", "priority/p0", "priority/custom")
	})
	f.s.rankBy(backlog.Keys(
		[]github.Issue{f.state().Issue, githubtest.Prioritised(githubtest.Labelled(8, issue.LabelTask), "p0")},
		map[int]bool{7: true, 8: true}, nil, map[int][]int{8: {7}},
	))
	if !f.s.ranks.Urgent(7) {
		t.Fatal("fixture did not inherit p0")
	}
	checkLabels := func(want ...string) {
		t.Helper()
		got := slices.DeleteFunc(f.prLabels(), func(l string) bool { return strings.HasPrefix(l, stage.Prefix) })
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("PR labels %v, want %v", got, want)
		}
	}
	f.must()
	checkLabels(issue.LabelTask, issue.LabelBug, "area/x", "area/y", "priority/p1", "priority/custom")
	writes := len(f.state().Writes)
	f.must()
	if len(f.state().Writes) != writes {
		t.Fatalf("unchanged pass wrote %v", f.state().Writes[writes:])
	}

	// Removing a copy by hand is repaired, without changing its ownership.
	f.removePRLabel("area/x")
	f.must()
	checkLabels(issue.LabelTask, issue.LabelBug, "area/x", "area/y", "priority/p1", "priority/custom")
	f.removeLabel("area/x")
	f.removeLabel("area/y")
	f.edit(func(st *githubtest.State) { st.Issue.FieldValues = githubtest.PriorityValue("p2") })
	f.must()
	checkLabels(issue.LabelTask, issue.LabelBug, "area/y", "priority/p2", "priority/custom")
	f.edit(func(st *githubtest.State) { st.Issue.FieldValues = nil })
	f.must()
	checkLabels(issue.LabelTask, issue.LabelBug, "area/y", "priority/custom")
}

// Rejects making label maintenance depend on keeping an issue selected for
// delivery, or using a label-only pass to work an unselected or excluded issue.
func TestMirrorLabelsAfterDeselection(t *testing.T) {
	for _, tc := range []struct {
		name, kind, removed string
		deselect            func(*fixture)
	}{
		{"design loses priority", "kind/design", "priority/p1", func(f *fixture) {
			f.edit(func(st *githubtest.State) { st.Issue.FieldValues = nil })
		}},
		{"task loses selection label", issue.LabelTask, issue.LabelTask, func(f *fixture) {
			f.removeLabel(issue.LabelTask)
		}},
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

// Reject treating an unnamed REST issue field as a cleared priority when
// resolving the field's name fails. Other label copies can still converge.
func TestMirrorLabelsUnresolvedPriority(t *testing.T) {
	f := newFixture(t, "area/x")
	f.addOpenPR()
	f.edit(func(st *githubtest.State) {
		st.CIStatus = "in_progress"
		st.Issue.FieldValues = githubtest.PriorityValue("p1")
		st.PR.Labels = labelsNamed("priority/p1")
		st.StripFieldNames = true
		st.FailFieldLookup = true
	})
	f.must()
	if pr := f.state().PR; !pr.HasLabel("priority/p1") || !pr.HasLabel("area/x") {
		t.Fatalf("unresolved priority changed display or prevented mirroring: %v", f.prLabels())
	}
	before := len(f.state().Writes)
	f.must()
	if len(f.state().Writes) != before {
		t.Fatalf("unresolved priority caused repeated writes: %v", f.state().Writes[before:])
	}
	f.edit(func(st *githubtest.State) {
		st.FailFieldLookup = false
		st.Issue.FieldValues = githubtest.PriorityValue("p2")
	})
	f.must()
	if pr := f.state().PR; pr.HasLabel("priority/p1") || !pr.HasLabel("priority/p2") {
		t.Fatalf("resolved priority did not update display: %v", f.prLabels())
	}
	f.edit(func(st *githubtest.State) { st.Issue.FieldValues = nil })
	f.must()
	if f.state().PR.HasLabel("priority/p2") {
		t.Fatalf("cleared priority did not clear display: %v", f.prLabels())
	}
}

// A target can name its design and spike labels differently, but even a
// configured tool-prefixed label must stay on its own side of the projection.
func TestMirrorLabelsConfiguredKinds(t *testing.T) {
	f := newFixture(t, "decision", "design-kind", "investigate", issue.LabelEpic, issue.LabelNoPlan)
	f.s.config().Issues = config.Issues{
		DesignLabel: "decision",
		DesignKind:  "design-kind",
		SpikeLabel:  "investigate",
	}
	f.addOpenPR()
	f.edit(func(st *githubtest.State) { st.CIStatus = "in_progress" })
	f.must()
	for _, label := range []string{"decision", "design-kind", "investigate", issue.LabelEpic} {
		if !f.state().PR.HasLabel(label) {
			t.Errorf("missing kind label %q", label)
		}
	}
	f.s.config().Issues.DesignKind = issue.LabelNoPlan
	f.must()
	if f.state().PR.HasLabel(issue.LabelNoPlan) || f.state().PR.HasLabel("design-kind") {
		t.Fatalf("PR labels after configuration change = %v", f.prLabels())
	}
}

// Reject copying configured kinds into the priority projection's namespace.
func TestMirrorLabelsPriorityKind(t *testing.T) {
	for _, tc := range []struct {
		name, label string
		issues      config.Issues
		copied      bool
	}{
		{"design kind", "priority/p1", config.Issues{DesignKind: "priority/p1"}, false},
		{"design label", "priority/p1", config.Issues{DesignLabel: "priority/p1"}, false},
		{"spike label", "priority/p1", config.Issues{SpikeLabel: "priority/p1"}, false},
		{"custom priority", "priority/custom", config.Issues{DesignKind: "priority/custom"}, false},
		{"previously copied priority", "priority/custom", config.Issues{DesignKind: "priority/custom"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.label)
			f.s.config().Issues = tc.issues
			f.addOpenPR()
			f.edit(func(st *githubtest.State) {
				st.CIStatus = "in_progress"
				st.Issue.FieldValues = githubtest.PriorityValue("p2")
			})
			if tc.copied {
				// Simulate a copy kindling actually added through GitHub.
				if err := f.s.gh.AddLabel(context.Background(), 70, tc.label); err != nil {
					t.Fatal(err)
				}
				f.seed(func(d *issue.Document) {
					d.EditPR(70, func(p *issue.PullRequestRecords) { p.Labels = []string{tc.label} })
				})
			}
			f.must()
			if pr := f.state().PR; !pr.HasLabel("priority/p2") || pr.HasLabel(tc.label) {
				t.Fatalf("PR labels = %v, want only priority/p2 in the priority namespace", f.prLabels())
			}
			before := len(f.state().Writes)
			for range 2 {
				f.must()
				if len(f.state().Writes) != before {
					t.Fatalf("unchanged pass wrote %v", f.state().Writes[before:])
				}
			}
		})
	}
}

// Rejects recording ownership after the label write: a lost response would
// leave a copy kindling could not later remove.
func TestMirrorLabelsInterruptedWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		lost bool
	}{
		{"before add", false},
		{"after add", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "area/x")
			f.addOpenPR()
			f.edit(func(st *githubtest.State) {
				st.CIStatus = "in_progress"
				st.FailOn = "POST issues/70/labels"
				st.Lost = tc.lost
			})
			if err := f.reconcile(); err == nil {
				t.Fatal("expected interrupted label write")
			}
			if got := f.document().PullRequests[70].Labels; !slices.Equal(got, []string{"area/x"}) {
				t.Fatalf("copy record after interrupted add = %v", got)
			}
			f.must()
			if !f.state().PR.HasLabel("area/x") {
				t.Fatal("missing copy after retry")
			}
			f.removeLabel("area/x")
			f.edit(func(st *githubtest.State) {
				st.FailAt = len(st.Writes) + 1
				st.Lost = true
			})
			if err := f.reconcile(); err == nil {
				t.Fatal("expected lost removal response")
			}
			f.must()
			if f.state().PR.HasLabel("area/x") || len(f.document().PullRequests[70].Labels) != 0 {
				t.Fatal("interrupted removal did not settle")
			}
		})
	}
}

// Reject trusting the copy record as evidence of who added a label after an
// interrupted write.
func TestMirrorLabelsKeepsMaintainerAddAfterFailedAdd(t *testing.T) {
	f := newFixture(t, "area/x")
	f.addOpenPR()
	f.edit(func(st *githubtest.State) {
		st.CIStatus = "in_progress"
		st.FailOn = "POST issues/70/labels"
	})
	if err := f.reconcile(); err == nil {
		t.Fatal("expected failed label write")
	}
	if f.state().PR.HasLabel("area/x") {
		t.Fatal("failed write added the label")
	}
	if got := f.document().PullRequests[70].Labels; !slices.Equal(got, []string{"area/x"}) {
		t.Fatalf("copy record after failed add = %v", got)
	}
	f.edit(func(st *githubtest.State) { st.AddPRLabel("area/x", "maintainer") })
	f.must()
	f.removeLabel("area/x")
	f.must()
	if !f.state().PR.HasLabel("area/x") {
		t.Fatal("maintainer label was removed")
	}
	if got := f.document().PullRequests[70].Labels; len(got) != 0 {
		t.Fatalf("copy record after preserving maintainer label = %v", got)
	}
}

// Reject checking for any prior kindling add, or discarding copy records when
// the event history is temporarily unavailable.
func TestMirrorLabelsChecksLatestAddAfterEventReadFailure(t *testing.T) {
	f := newFixture(t, "area/x", "area/y")
	f.addOpenPR()
	f.edit(func(st *githubtest.State) { st.CIStatus = "in_progress" })
	f.must()
	f.removePRLabel("area/x")
	f.edit(func(st *githubtest.State) { st.AddPRLabel("area/x", "maintainer") })
	f.removeLabel("area/x")
	f.removeLabel("area/y")
	f.edit(func(st *githubtest.State) { st.FailOn = "GET issues/70/events" })
	if err := f.reconcile(); err == nil {
		t.Fatal("expected failed event read")
	}
	if pr := f.state().PR; !pr.HasLabel("area/x") || !pr.HasLabel("area/y") {
		t.Fatal("label removed without event history")
	}
	if got := f.document().PullRequests[70].Labels; !slices.Equal(got, []string{"area/x", "area/y"}) {
		t.Fatalf("copy records after failed event read = %v", got)
	}
	f.must()
	if pr := f.state().PR; !pr.HasLabel("area/x") || pr.HasLabel("area/y") {
		t.Fatalf("PR labels after event read retry = %v", f.prLabels())
	}
	if got := f.document().PullRequests[70].Labels; len(got) != 0 {
		t.Fatalf("copy records after event read retry = %v", got)
	}
}

// Neither a hold on the issue nor one on the pull request permits mirroring.
func TestMirrorLabelsHeld(t *testing.T) {
	t.Parallel()
	for _, onIssue := range []bool{false, true} {
		f := newSerialFixture(t, issue.LabelTask, "area/x")
		f.addOpenPR()
		f.edit(func(st *githubtest.State) {
			st.PR.Labels = labelsNamed("area/old", "priority/p0")
			if onIssue {
				st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
				st.PR.Labels = append(st.PR.Labels, github.Label{Name: stage.Prefix + "Action needed"})
			} else {
				st.PR.Labels = append(st.PR.Labels, github.Label{Name: issue.LabelActionNeeded})
			}
		})
		f.seed(func(d *issue.Document) {
			d.EditPR(70, func(p *issue.PullRequestRecords) { p.Labels = []string{"area/old"} })
		})
		f.must()
		for _, w := range f.state().Writes {
			if strings.Contains(w, "/labels") {
				t.Fatalf("held issue wrote a label: %s", w)
			}
		}
	}
}

// Reject letting either projection restore missing labels on an ineligible PR.
func TestPRLabelProjectionsSkipIneligiblePR(t *testing.T) {
	for _, tc := range []struct {
		name           string
		makeIneligible func(*githubtest.State)
	}{
		{"held issue", func(st *githubtest.State) {
			st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
			st.PR.Labels = labelsNamed(stage.Prefix + "Action needed")
		}},
		{"closed PR", func(st *githubtest.State) { st.PR.State = "closed" }},
		{"closed issue", func(st *githubtest.State) { st.Issue.State = "closed" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := waitingPR(t)
			f.edit(func(st *githubtest.State) { st.Issue.Labels = labelsNamed(issue.LabelTask, "area/x") })
			f.must()
			f.edit(func(st *githubtest.State) {
				// Remove projected labels and arrange the stage display so it needs no repair.
				st.PR.Labels = nil
				tc.makeIneligible(st)
			})
			before := len(f.state().Writes)
			f.must()
			for _, w := range f.state().Writes[before:] {
				if strings.Contains(w, "issues/70/labels") {
					t.Fatalf("ineligible PR wrote a label: %s", w)
				}
			}
		})
	}
}
