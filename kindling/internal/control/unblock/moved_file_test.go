package unblock_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

var movedFileTriageStart = time.Date(2026, 12, 5, 1, 2, 3, 456789000, time.UTC)

func movedFileTriaged(started time.Time, action, defect string) ledger.Attempt {
	d := filingtest.LeaseDraft()
	return decidetest.TriageRow(ledger.Triage{Action: action, Title: d.Title, Body: d.Body, Reason: "needs it", Defect: defect}, decidetest.WithStarted(started))
}

// created is the one issue a triage opened, and its sorted labels.
func (h *movedHarness) movedFileCreated() (github.Issue, []string) {
	h.t.Helper()
	made := h.g.Created()
	if len(made) != 1 {
		h.t.Fatalf("%d issues filed", len(made))
	}
	var labels []string
	for _, l := range h.state().View(made[0].Number).Labels {
		labels = append(labels, l.Name)
	}
	slices.Sort(labels)
	return made[0], labels
}

// Triage filed with a marker that has no key. A replay of the same triage entry
// finds that issue, though it is closed: an implementation that ignores markers
// from before keys files it again.
func TestTriageReplayFindsAnOldFiling(t *testing.T) {
	h := newMovedHarness(t)
	old, err := issue.EncodeMarker(issue.KindOrigin, struct {
		For     int       `json:"for"`
		Started time.Time `json:"started"`
	}{7, movedFileTriageStart})
	if err != nil {
		t.Fatal(err)
	}
	d := filingtest.LeaseDraft()
	h.add(github.Issue{Number: 60, Title: d.Title, Body: d.Body + "\n\n" + old, State: "closed"})
	h.record(movedFileTriaged(movedFileTriageStart, ledger.TriageTask, ""))

	h.refused("#60, which is closed")

	if h.writes("POST issues") != 0 || len(h.state().Edges[7]) != 0 {
		t.Errorf("writes %q", h.state().Writes)
	}
}

// An accepted write is not a link, so nothing is reported.
func TestTriageReportsOnlyAfterReadBack(t *testing.T) {
	h := newMovedHarness(t)
	h.edit(func(st *githubtest.State) { st.HideEdges = 7 })
	h.record(movedFileTriaged(movedFileTriageStart, ledger.TriageTask, ""))

	if err := h.apply(); err == nil {
		t.Fatal("the filing was reported")
	}
	if len(h.state().Edges[7]) != 0 {
		t.Errorf("edges %v", h.state().Edges)
	}
}

// Checking only direct blockers would link 7 to 40 and close the cycle.
func TestTriageRefusesCycle(t *testing.T) {
	h := newMovedHarness(t)
	d := filingtest.LeaseDraft()
	h.add(github.Issue{Number: 40, Title: d.Title, Body: d.Body})
	h.add(github.Issue{Number: 41, Title: "Forty-one", Body: "Between"})
	h.edit(func(st *githubtest.State) { st.Edges = map[int][]int{40: {41}, 41: {7}} })
	h.record(movedFileTriaged(movedFileTriageStart, ledger.TriageTask, ""))

	h.refused("cycle")

	if len(h.state().Edges[7]) != 0 || h.writes("POST issues") != 0 {
		t.Errorf("edges %v, writes %q", h.state().Edges, h.state().Writes)
	}
}

// An implementation that opens the issue itself has no key, no parent and no
// duplicate check.
func TestTriageFilesThroughTheOperation(t *testing.T) {
	h := newMovedHarness(t)
	h.add(github.Issue{Number: 30, Title: "Epic 30 about unrelated things", Body: "Group of work number 30", Type: &github.IssueType{Name: issue.TypeEpic}})
	h.edit(func(st *githubtest.State) {
		st.Parent = 30
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "area/x"})
	})
	h.record(movedFileTriaged(movedFileTriageStart, ledger.TriageTask, ""))

	h.mustApply()

	made, labels := h.movedFileCreated()
	o, err := issue.OriginOf(made, func(login string) bool { return login == "me" })
	if err != nil || o == nil || o.For != 7 || o.DraftKey() != (issue.Origin{Started: movedFileTriageStart}).DraftKey() || !strings.HasPrefix(o.DraftKey(), "triage-") {
		t.Errorf("origin %+v, %v", o, err)
	}
	if !slices.Contains(labels, issue.LabelTask) || !slices.Contains(labels, "area/x") ||
		h.gh.ParentOf(h.state().View(made.Number)) != 30 || !slices.Equal(h.state().Edges[7], []int{made.Number}) {
		t.Errorf("labels %v, edges %v", labels, h.state().Edges)
	}

	// A second triage that asks for the same work is a duplicate of the issue.
	h.record(movedFileTriaged(movedFileTriageStart, ledger.TriageTask, ""), movedFileTriaged(movedFileTriageStart.Add(time.Hour), ledger.TriageTask, ""))
	h.mustApply()

	if len(h.g.Created()) != 1 || !slices.Equal(h.state().Edges[7], []int{made.Number}) {
		t.Errorf("issues filed %d, edges %v", len(h.g.Created()), h.state().Edges)
	}
}

// Rejects misclassifying a defect, assigning the top priority to every defect,
// or labelling a triage task as needing no plan.
func TestTriageLabelsADefect(t *testing.T) {
	for name, tt := range map[string]struct {
		action, defect, option string
		kindling               bool
		want                   []string
	}{
		"none":                  {ledger.TriageTask, issue.DefectNone, "", false, []string{"kind/task", "kindling"}},
		"a ledger entry before": {ledger.TriageTask, "", "", false, []string{"kind/task", "kindling"}},
		"merged":                {ledger.TriageTask, issue.DefectMerged, "", false, []string{"bug", "kind/task", "kindling"}},
		"fails a check":         {ledger.TriageTask, issue.DefectFailsCheck, "p0", false, []string{"bug", "kind/task", "kindling"}},
		"a design that fails":   {ledger.TriageDesign, issue.DefectFailsCheck, "p0", false, []string{"bug", "kind/design"}},
		"changes kindling":      {ledger.TriageTask, issue.DefectMerged, "p0", true, []string{"bug", "kind/task", "kindling"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMovedHarness(t)
			a := movedFileTriaged(movedFileTriageStart, tt.action, tt.defect)
			a.Triage.KindlingChange = tt.kindling
			h.record(a)

			h.mustApply()

			made, labels := h.movedFileCreated()
			if !slices.Equal(labels, tt.want) {
				t.Errorf("labels %v, want %v", labels, tt.want)
			}
			githubtest.AssertPriority(t, made, tt.option)
		})
	}
}

// Rejects adding the labels to whatever issue stands for the draft, which would
// overrule a priority the maintainer set.
func TestRepeatedDefectKeepsItsLabels(t *testing.T) {
	h := newMovedHarness(t)
	d := filingtest.LeaseDraft()
	h.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body, Labels: []github.Label{{Name: "priority/p1"}}, FieldValues: githubtest.PriorityValue("p3")})
	h.record(movedFileTriaged(movedFileTriageStart, ledger.TriageTask, issue.DefectFailsCheck))

	h.mustApply()

	st := h.state()
	matched := st.View(50)
	if got := matched.FieldOption("Priority"); got != "p3" {
		t.Errorf("matched issue Priority = %q, want p3", got)
	}
	if len(h.g.Created()) != 0 || !slices.Equal(st.Edges[7], []int{50}) || len(matched.Labels) != 1 || matched.Labels[0].Name != "priority/p1" {
		t.Errorf("created %d, edges %v, labels %v", len(h.g.Created()), st.Edges, matched.Labels)
	}
}

// A split whose marker cannot fit is refused before any filing effects, so it
// leaves no reservation on the parent epic.
func TestTriageSplitRefusalLeavesNoRegistration(t *testing.T) {
	h := newMovedHarness(t)
	h.add(github.Issue{Number: 30, Title: "Epic 30 about unrelated things", Body: "Group of work number 30", Type: &github.IssueType{Name: issue.TypeEpic}})
	h.edit(func(st *githubtest.State) {
		st.Parent, st.TrackPR = 30, false
		st.Issue.Body = strings.Repeat("x", issue.MaxCommentBody)
	})
	h.replan(replanDecision(ledger.TriageSplit, ""), "")

	h.refused("no room to record the pending split")

	if claimed, err := h.store.ClaimEpic(30, 0, ""); err != nil || !claimed {
		t.Fatalf("refused split still reserves the parent: %t, %v", claimed, err)
	}
	if h.writes("POST issues") != 0 || h.writes("PATCH issues/7") != 0 {
		t.Fatalf("refused split made filing writes: %v", h.state().Writes)
	}
}
