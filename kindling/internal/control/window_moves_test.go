package control

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"

	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func hotAnswers(decisions map[string]string) string {
	var answers []roles.SpreadAnswer
	for path, decision := range decisions {
		answers = append(answers, windowAnswer(hotKey(path), decision))
	}
	return jobstest.JSON(windowResult{Status: "done", SpreadAnswers: answers})
}

// Reject a review wired without the stored window's rows.
func TestUnitContextAnnotatesDueReview(t *testing.T) {
	h := &scriptedReviewer{}
	f, _, _ := spreadFixture(t, h, false, 100)
	head := f.repo.Commit("kindling/issue-7", map[string]string{"unit/new.go": "package unit\n"}, "add a file")
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
	f.record(decidetest.Implemented(head, 0))
	key := spread.Key{Measure: spread.UnitShare, Path: "unit", Unit: true}
	if err := f.s.spreadRow().Edit(func(d *window.Document) {
		d.Cursor = "window-end"
		d.Summaries = map[string]window.Summary{d.Cursor: {
			Paths: f.s.config().Architecture,
			Units: []spread.Signal{{Key: key, Count: 90, Denominator: 300, Threshold: 25}},
		}}
	}); err != nil {
		t.Fatal(err)
	}
	o := spreadObserve(t, f)
	h.results = []string{jobstest.JSON(archResult{Status: "judged", SpreadAnswers: []roles.SpreadAnswer{jobstest.SpreadAnswer(o.SpreadHead.Candidates[0], "leave")}})}

	if err := runArchReview(f.s, t.Context(), jobOf(o), o, "two/c/low"); err != nil {
		t.Fatal(err)
	}

	if len(h.specs) != 1 || !strings.Contains(h.specs[0].Brief, "\n## Units gaining code files\n") {
		t.Fatalf("the review's brief lacks the unit rows: %d launches", len(h.specs))
	}
}
