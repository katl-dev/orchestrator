package unblock_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func taskDecision() ledger.Triage {
	return ledger.Triage{
		Action:    ledger.TriageTask,
		Title:     "Adapt the lease parser",
		Defect:    issue.DefectNone,
		Reason:    "The source needs a lease parser that accepts typed needs.",
		Body:      filingtest.FormBody("Use the typed Need when parsing leases.", "the parser accepts leases with typed needs."),
		BlockedBy: []int{30},
	}
}

func (h *movedHarness) last() ledger.Attempt {
	h.t.Helper()
	l := controltest.Load(h.t, h.store, 7).Ledger
	return *l.Last()
}

// A filed issue is one generation further from the root than its source, and
// one that names a blocker is linked both ways. A closed blocker refuses it.
func TestTriageFilesTask(t *testing.T) {
	for _, state := range []string{"open", "closed"} {
		t.Run(state, func(t *testing.T) {
			h := newMovedHarness(t)
			h.add(github.Issue{Number: 30, State: state, Title: "Add the typed Need"})
			h.record(decidetest.TriageRow(taskDecision(), decidetest.WithStarted(decidetest.PlanStarted)))
			o := h.facts()
			o.Generation = 1

			err := h.u.Apply(t.Context(), o, decidetest.Limits)

			filed := h.g.Created()
			if state == "closed" {
				if err == nil || !strings.Contains(err.Error(), "#30 is not an open issue") || len(filed) != 0 {
					t.Fatalf("Apply = %v, filed %v, want a refusal that files nothing", err, filed)
				}
				return
			}
			if err != nil || len(filed) != 1 {
				t.Fatalf("Apply = %v, filed %v", err, filed)
			}
			part := filed[0].Number
			if st := h.state(); !slices.Equal(st.Edges[part], []int{30}) || !slices.Equal(st.Edges[7], []int{part}) {
				t.Errorf("dependencies = %v, want #%d blocked by #30 and #7 by it", st.Edges, part)
			}
			origin, err := issue.OriginOf(filed[0], func(login string) bool { return login == "me" })
			if err != nil || origin == nil || origin.Generation != 2 {
				t.Errorf("origin = %+v, %v, want generation 2", origin, err)
			}
		})
	}
}

// A decision containing a closed issue is refused before any link is written.
func TestExistingRefusesPartiallyValidPrerequisites(t *testing.T) {
	h := newMovedHarness(t)
	h.add(github.Issue{Number: 32})
	h.add(github.Issue{Number: 39, State: "closed"})
	h.record(decidetest.TriageRow(ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{32, 39}}))

	h.refused("#39 is not an open issue")

	if got := h.writes(linkWrite); got != 0 {
		t.Errorf("wrote %d links before validation finished", got)
	}
}

// Links that GitHub accepts and does not show are still recorded, all of them,
// once each.
func TestExistingRecordsHiddenPrerequisites(t *testing.T) {
	h := newMovedHarness(t)
	blockers := []int{32, 39, 43}
	for _, n := range blockers {
		h.add(github.Issue{Number: n})
	}
	h.edit(func(st *githubtest.State) { st.HideEdges = 7 })
	h.record(decidetest.TriageRow(ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{32, 39, 43, 39}, Reason: "All three."}))

	h.mustApply()

	if st := h.state(); !slices.Equal(st.Hidden[7], blockers) {
		t.Fatalf("links = %v", st.Hidden[7])
	}
	if last := h.last(); last.Outcome != ledger.OutcomeDeferred || !slices.Equal(last.Blockers, blockers) || !strings.Contains(last.Detail, "#32, #39, #43") {
		t.Errorf("completion = %+v", last)
	}
	if len(h.g.CommentsOn(7, "**Blocked by #32, #39, #43.**")) != 1 {
		t.Error("the status comment should name all prerequisites")
	}
}

// A stop links the open issues it names, and no closed one.
func TestStopLinksOpenNamedPrerequisites(t *testing.T) {
	h := newMovedHarness(t)
	h.add(github.Issue{Number: 30})
	h.add(github.Issue{Number: 31, State: "closed"})
	h.record(decidetest.StoppedRow(config.RolePlanner, decidetest.PrerequisiteNeed(30, 31)))

	h.mustApply()

	if st := h.state(); !slices.Equal(st.Edges[7], []int{30}) {
		t.Errorf("links = %v, want #30 only", st.Edges[7])
	}
	if last := h.last(); last.Outcome != ledger.OutcomeLinked || !slices.Equal(last.Blockers, []int{30}) {
		t.Errorf("completion = %+v", last)
	}
}

// A partly applied stop is finished by a repeat, which writes each link once
// and one completion.
func TestStopLinkSurvivesInterruption(t *testing.T) {
	for _, tc := range []struct {
		name, fail string
		numbers    []int
		released   bool
	}{
		{name: "lost link response", fail: linkWrite, numbers: []int{30}},
		{name: "before the ledger write", fail: "POST issues/7/comments", numbers: []int{30}},
		{name: "partially linked set", fail: linkWrite, numbers: []int{30, 31}},
		{name: "partially linked release", fail: linkWrite, numbers: []int{30, 31}, released: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMovedHarness(t)
			for _, n := range tc.numbers {
				h.add(github.Issue{Number: n})
			}
			history := []ledger.Attempt{decidetest.StoppedRow(config.RolePlanner, decidetest.PrerequisiteNeed(tc.numbers...))}
			if tc.released {
				history = append(history, decidetest.KindlingRow(ledger.OutcomeEscalated), decidetest.KindlingRow(ledger.OutcomeReleased))
			}
			h.record(history...)
			facts := func() error {
				o := h.facts()
				o.NamedOpen = tc.numbers
				return h.u.Apply(t.Context(), o, decidetest.Limits)
			}
			h.edit(func(st *githubtest.State) { st.FailOn, st.Lost = tc.fail, true })
			if err := facts(); err == nil {
				t.Fatal("expected an interrupted link")
			}

			if h.last().Outcome != ledger.OutcomeLinked {
				if err := facts(); err != nil {
					t.Fatal(err)
				}
			}

			linked := 0
			for _, a := range controltest.Load(t, h.store, 7).Ledger.Attempts {
				if a.Outcome == ledger.OutcomeLinked {
					linked++
				}
			}
			if st := h.state(); !slices.Equal(st.Edges[7], tc.numbers) || linked != 1 || h.writes(linkWrite) != len(tc.numbers) {
				t.Errorf("links = %v, completions = %d, writes = %d", st.Edges[7], linked, h.writes(linkWrite))
			}
		})
	}
}

// A split must find its own issue after a lost response even if a similar
// issue exists or the issue it filed has already closed.
func TestSplitRecoversFilingAfterLostResponse(t *testing.T) {
	for _, tc := range []struct {
		name, failure string
		epic, closed  bool
		keep          bool
	}{
		{name: "standalone after create", failure: "POST issues"},
		{name: "sibling after link", failure: linkWrite, epic: true},
		{name: "closed after create", failure: "POST issues", closed: true},
		{name: "kept pull request after link", failure: linkWrite, keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMovedHarness(t)
			disposition, head := "", ""
			if tc.keep {
				disposition, head = ledger.PrKeep, h.pullRequest()
			}
			decision := replanDecision(ledger.TriageSplit, disposition)
			h.add(github.Issue{Number: 30, Title: decision.Title, Body: decision.Body})
			if tc.epic {
				controltest.AddEpic(h.g, 20)
				sibling := github.Issue{ID: 21000, Number: 21, State: "open", Body: "**Accepts:** #20"}
				h.add(sibling)
				h.edit(func(st *githubtest.State) {
					st.Parent, st.Parents = 20, map[int]int{21: 20}
					st.SubIssues = map[int][]github.Issue{20: {st.Issue, sibling}}
				})
			}
			h.replan(decision, head)
			h.edit(func(st *githubtest.State) { st.Lost, st.FailOn = true, tc.failure })
			if err := h.apply(); err == nil || len(h.g.Created()) != 1 {
				t.Fatalf("failure did not persist the first filing: %v, writes %v", err, h.state().Writes)
			}
			part := h.g.Created()[0].Number
			if tc.closed {
				h.edit(func(st *githubtest.State) { st.Update(part, func(i *github.Issue) { i.State = "closed" }) })
			}

			h.mustApply()

			st := h.state()
			if len(h.g.Created()) != 1 || h.writes("POST issues") != 1 ||
				!strings.Contains(st.Issue.Body, "the queue expires leases") || strings.Contains(st.Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
				t.Fatalf("split did not settle: %+v, writes %v", st.Issue, st.Writes)
			}
			if tc.epic && (st.Parents[part] != 20 || len(st.Edges[21]) != 0) {
				t.Errorf("split did not become a sibling without extra links: parents %v, edges %v", st.Parents, st.Edges)
			}
			if !tc.epic && st.Parents[part] != 0 {
				t.Errorf("standalone split has parent %d", st.Parents[part])
			}
			last := h.last()
			if last.Outcome != ledger.OutcomeReplanned || last.Replan.SplitPart != part {
				t.Errorf("completion = %+v", last)
			}
			if !tc.closed && !slices.Equal(st.Edges[7], []int{part}) {
				t.Errorf("source dependencies %v, want only #%d", st.Edges[7], part)
			}
			if tc.closed && len(last.RecordedBlockers()) != 0 {
				t.Errorf("already closed part recorded as a blocker: %v", last.RecordedBlockers())
			}
			if tc.keep && (st.PR.State != "open" || !h.branchExists()) {
				t.Error("the split closed the pull request it was asked to keep")
			}
		})
	}
}
