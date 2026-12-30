package prlabels_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/prlabels"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

type labelled struct {
	githubtest.GitHub
	t      *testing.T
	gh     *github.Client
	store  *store.Store
	issues config.Issues
	labels *prlabels.Labels
}

// newLabelled is issue 7, carrying names, with its open pull request 70.
func newLabelled(t *testing.T, names ...string) *labelled {
	t.Helper()
	pr := githubtest.OpenPR("abc", false)
	pr.Head.Ref = issue.BranchName(7)
	i := githubtest.Labelled(7, names...)
	i.State = "open"
	g, gh := controltest.NewGitHub(t, &githubtest.State{Issue: i, PR: pr})
	l := &labelled{GitHub: g, t: t, gh: gh, store: controltest.OpenStore(t, t.TempDir())}
	l.labels = prlabels.New(gh, l.store, func() config.Issues { return l.issues }, func() string { return "me" })
	return l
}

// observed reads the issue and pull request as a pass does.
func (l *labelled) observed() observe.Observation {
	l.t.Helper()
	v, err := l.gh.Observe(l.t.Context(), 7, issue.BranchName(7))
	if err != nil {
		l.t.Fatal(err)
	}
	return observe.Observation{
		Facts:       decide.Facts{Snapshot: issue.Snapshot{Issue: v.Issue, PR: v.PR}},
		LabelCopies: l.records(),
	}
}

func (l *labelled) pass() error { return l.labels.Show(l.t.Context(), l.observed()) }

func (l *labelled) must() {
	l.t.Helper()
	if err := l.pass(); err != nil {
		l.t.Fatal(err)
	}
}

func (l *labelled) records() []string {
	l.t.Helper()
	return controltest.Load(l.t, l.store, 7).PullRequests[70].Labels
}

func (l *labelled) prNames() []string {
	var names []string
	for _, label := range l.State().PR.Labels {
		names = append(names, label.Name)
	}
	return names
}

func named(names ...string) []github.Label {
	return githubtest.Labelled(0, names...).Labels
}

// Reject copying arbitrary labels and treating a matching label already on the
// PR as a copy owned by kindling.
func TestMirrorLabels(t *testing.T) {
	l := newLabelled(t, issue.LabelTask, issue.LabelBug, "area/x", "area/y", issue.LabelNoPlan, "kindling/skip", "kind/other", "priority/p3")
	l.Edit(func(st *githubtest.State) {
		st.Issue.FieldValues = githubtest.PriorityValue("p1")
		st.PR.Labels = named("area/y", "priority/p0", "priority/custom")
	})
	checkLabels := func(want ...string) {
		t.Helper()
		got := l.prNames()
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("PR labels %v, want %v", got, want)
		}
	}
	l.must()
	checkLabels(issue.LabelTask, issue.LabelBug, "area/x", "area/y", "priority/p1", "priority/custom")
	writes := len(l.State().Writes)
	l.must()
	if len(l.State().Writes) != writes {
		t.Fatalf("unchanged pass wrote %v", l.State().Writes[writes:])
	}

	// Removing a copy by hand is repaired, without changing its ownership.
	l.RemovePRLabel("area/x")
	l.must()
	checkLabels(issue.LabelTask, issue.LabelBug, "area/x", "area/y", "priority/p1", "priority/custom")
	l.RemoveLabel("area/x")
	l.RemoveLabel("area/y")
	l.Edit(func(st *githubtest.State) { st.Issue.FieldValues = githubtest.PriorityValue("p2") })
	l.must()
	checkLabels(issue.LabelTask, issue.LabelBug, "area/y", "priority/p2", "priority/custom")
	l.Edit(func(st *githubtest.State) { st.Issue.FieldValues = nil })
	l.must()
	checkLabels(issue.LabelTask, issue.LabelBug, "area/y", "priority/custom")
}

// Reject treating an unnamed REST issue field as a cleared priority when
// resolving the field's name fails. Other label copies can still converge.
func TestMirrorLabelsUnresolvedPriority(t *testing.T) {
	l := newLabelled(t, "area/x")
	l.Edit(func(st *githubtest.State) {
		st.Issue.FieldValues = githubtest.PriorityValue("p1")
		st.PR.Labels = named("priority/p1")
		st.StripFieldNames = true
		st.FailFieldLookup = true
	})
	l.must()
	if pr := l.State().PR; !pr.HasLabel("priority/p1") || !pr.HasLabel("area/x") {
		t.Fatalf("unresolved priority changed display or prevented mirroring: %v", l.prNames())
	}
	before := len(l.State().Writes)
	l.must()
	if len(l.State().Writes) != before {
		t.Fatalf("unresolved priority caused repeated writes: %v", l.State().Writes[before:])
	}
	l.Edit(func(st *githubtest.State) {
		st.FailFieldLookup = false
		st.Issue.FieldValues = githubtest.PriorityValue("p2")
	})
	l.must()
	if pr := l.State().PR; pr.HasLabel("priority/p1") || !pr.HasLabel("priority/p2") {
		t.Fatalf("resolved priority did not update display: %v", l.prNames())
	}
	l.Edit(func(st *githubtest.State) { st.Issue.FieldValues = nil })
	l.must()
	if l.State().PR.HasLabel("priority/p2") {
		t.Fatalf("cleared priority did not clear display: %v", l.prNames())
	}
}

// A target can name its design and spike labels differently, but even a
// configured tool-prefixed label must stay on its own side of the projection.
func TestMirrorLabelsConfiguredKinds(t *testing.T) {
	l := newLabelled(t, "decision", "design-kind", "investigate", issue.LabelEpic, issue.LabelNoPlan)
	l.issues = config.Issues{DesignLabel: "decision", DesignKind: "design-kind", SpikeLabel: "investigate"}
	l.must()
	for _, label := range []string{"decision", "design-kind", "investigate", issue.LabelEpic} {
		if !l.State().PR.HasLabel(label) {
			t.Errorf("missing kind label %q", label)
		}
	}
	l.issues.DesignKind = issue.LabelNoPlan
	l.must()
	if pr := l.State().PR; pr.HasLabel(issue.LabelNoPlan) || pr.HasLabel("design-kind") {
		t.Fatalf("PR labels after configuration change = %v", l.prNames())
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
			l := newLabelled(t, tc.label)
			l.issues = tc.issues
			l.Edit(func(st *githubtest.State) { st.Issue.FieldValues = githubtest.PriorityValue("p2") })
			if tc.copied {
				// Simulate a copy kindling actually added through GitHub.
				if err := l.gh.AddLabel(t.Context(), 70, tc.label); err != nil {
					t.Fatal(err)
				}
				controltest.Edit(t, l.store, 7, func(d *issue.Document) {
					d.EditPR(70, func(p *issue.PullRequestRecords) { p.Labels = []string{tc.label} })
				})
			}
			l.must()
			if pr := l.State().PR; !pr.HasLabel("priority/p2") || pr.HasLabel(tc.label) {
				t.Fatalf("PR labels = %v, want only priority/p2 in the priority namespace", l.prNames())
			}
			before := len(l.State().Writes)
			for range 2 {
				l.must()
				if len(l.State().Writes) != before {
					t.Fatalf("unchanged pass wrote %v", l.State().Writes[before:])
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
			l := newLabelled(t, "area/x")
			l.Edit(func(st *githubtest.State) { st.FailOn, st.Lost = "POST issues/70/labels", tc.lost })
			if err := l.pass(); err == nil {
				t.Fatal("expected interrupted label write")
			}
			if got := l.records(); !slices.Equal(got, []string{"area/x"}) {
				t.Fatalf("copy record after interrupted add = %v", got)
			}
			l.must()
			if !l.State().PR.HasLabel("area/x") {
				t.Fatal("missing copy after retry")
			}
			l.RemoveLabel("area/x")
			l.Edit(func(st *githubtest.State) { st.FailAt, st.Lost = len(st.Writes)+1, true })
			if err := l.pass(); err == nil {
				t.Fatal("expected lost removal response")
			}
			l.must()
			if l.State().PR.HasLabel("area/x") || len(l.records()) != 0 {
				t.Fatal("interrupted removal did not settle")
			}
		})
	}
}

// Reject trusting the copy record as evidence of who added a label after an
// interrupted write.
func TestMirrorLabelsKeepsMaintainerAddAfterFailedAdd(t *testing.T) {
	l := newLabelled(t, "area/x")
	l.Edit(func(st *githubtest.State) { st.FailOn = "POST issues/70/labels" })
	if err := l.pass(); err == nil {
		t.Fatal("expected failed label write")
	}
	if l.State().PR.HasLabel("area/x") {
		t.Fatal("failed write added the label")
	}
	if got := l.records(); !slices.Equal(got, []string{"area/x"}) {
		t.Fatalf("copy record after failed add = %v", got)
	}
	l.Edit(func(st *githubtest.State) { st.AddPRLabel("area/x", "maintainer") })
	l.must()
	l.RemoveLabel("area/x")
	l.must()
	if !l.State().PR.HasLabel("area/x") {
		t.Fatal("maintainer label was removed")
	}
	if got := l.records(); len(got) != 0 {
		t.Fatalf("copy record after preserving maintainer label = %v", got)
	}
}

// Reject checking for any prior kindling add, or discarding copy records when
// the event history is temporarily unavailable.
func TestMirrorLabelsChecksLatestAddAfterEventReadFailure(t *testing.T) {
	l := newLabelled(t, "area/x", "area/y")
	l.must()
	l.RemovePRLabel("area/x")
	l.Edit(func(st *githubtest.State) { st.AddPRLabel("area/x", "maintainer") })
	l.RemoveLabel("area/x")
	l.RemoveLabel("area/y")
	l.Edit(func(st *githubtest.State) { st.FailOn = "GET issues/70/events" })
	if err := l.pass(); err == nil {
		t.Fatal("expected failed event read")
	}
	if pr := l.State().PR; !pr.HasLabel("area/x") || !pr.HasLabel("area/y") {
		t.Fatal("label removed without event history")
	}
	if got := l.records(); !slices.Equal(got, []string{"area/x", "area/y"}) {
		t.Fatalf("copy records after failed event read = %v", got)
	}
	l.must()
	if pr := l.State().PR; !pr.HasLabel("area/x") || pr.HasLabel("area/y") {
		t.Fatalf("PR labels after event read retry = %v", l.prNames())
	}
	if got := l.records(); len(got) != 0 {
		t.Fatalf("copy records after event read retry = %v", got)
	}
}

// Reject labelling a PR while its issue or itself is held, or once either is
// closed, by either the mirror or the maintainer mark.
func TestPRLabelProjectionsSkipIneligiblePR(t *testing.T) {
	hold := named(issue.LabelActionNeeded)[0]
	for _, tc := range []struct {
		name           string
		makeIneligible func(*githubtest.State)
	}{
		{"held issue", func(st *githubtest.State) { st.Issue.Labels = append(st.Issue.Labels, hold) }},
		{"held PR", func(st *githubtest.State) { st.PR.Labels = append(st.PR.Labels, hold) }},
		{"closed PR", func(st *githubtest.State) { st.PR.State = "closed" }},
		{"closed issue", func(st *githubtest.State) { st.Issue.State = "closed" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLabelled(t, issue.LabelTask, "area/x")
			l.Edit(func(st *githubtest.State) {
				st.PR.Labels = named("area/old", "priority/p0")
				tc.makeIneligible(st)
			})
			controltest.Edit(t, l.store, 7, func(d *issue.Document) {
				d.EditPR(70, func(p *issue.PullRequestRecords) { p.Labels = []string{"area/old"} })
			})
			o := l.observed()
			o.Own = []string{"kindling/main.go"}
			if err := l.labels.Show(t.Context(), o); err != nil {
				t.Fatal(err)
			}
			for _, w := range l.State().Writes {
				if strings.Contains(w, "/labels") {
					t.Fatalf("ineligible PR wrote a label: %s", w)
				}
			}
		})
	}
}
