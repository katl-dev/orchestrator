package control

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject using the crossing's window as the baseline, counting the correction,
// deciding with three later steps, or rejudging in the comparison's evaluation.
// Also reject a window review the loop built without the default branch's
// name, the repository or the issues' records.
func TestWindowCorrectionStatus(t *testing.T) {
	h := &scriptedReviewer{}
	f := windowFixture(t, h)
	f.windowStep("unclassified", 1)
	f.windowStep("unclassified", 2)
	f.windowStep("a.go", 1)
	f.windowStep("a.go", 2)
	h.results = []string{hotAnswers(map[string]string{"a.go": "issue"})}
	f.windowPass()
	doc := f.windowDoc()
	id := doc.Dispositions[window.ID(hotKey("a.go"))].Correction
	number := doc.Corrections[id].Issue
	if number == 0 {
		t.Fatal("finding did not bind to its filed issue")
	}

	immediatelyBefore := f.windowStep("a.go", 3)
	f.windowPass()
	f.repo.Run(f.repo.Origin, "mv", "a.go", "renamed.go")
	correction := f.repo.Commit("main", nil, "move the affected file")
	f.edit(func(st *githubtest.State) {
		st.Update(number, func(i *github.Issue) { i.State = "closed" })
		pr := githubtest.OpenPR("checked-head", false)
		pr.Number, pr.State, pr.Merged, pr.MergeCommitSHA = 91, "closed", true, correction
		pr.Base.Ref, pr.Head.Ref = "main", "manual-correction"
		st.OtherPRs = append(st.OtherPRs, *pr)
		st.RenderedWork = map[string]any{"closedByPullRequestsReferences": map[string]any{
			"nodes": []any{map[string]any{"number": 91, "repository": map[string]any{"nameWithOwner": "o/r"}}},
		}}
	})
	f.reserveSpread()
	for i := range 3 {
		if i == 1 {
			f.windowStep("renamed.go", 4)
		} else {
			f.windowStep("unclassified", 10+i)
		}
		f.reserveSpread()
		if f.windowDoc().Pending != nil {
			t.Fatal("covered key reserved while the after window filled")
		}
	}
	f.reopenStore()
	status := f.s.snapshot().Spread
	if status == nil || len(status.Corrections) != 1 {
		t.Fatalf("correction absent from restarted status: %+v", status)
	}
	c := status.Corrections[0]
	if c.State != window.CorrectionFilling || c.Have != 3 || c.Want != 4 || c.Result != nil || c.First != correction {
		t.Fatalf("premature comparison: %+v", c)
	}
	if len(h.specs) != 1 {
		t.Fatal("covered key rejudged while the after window filled")
	}

	afterEnd := f.windowStep("renamed.go", 5)
	f.reserveSpread()
	f.reopenStore()
	status = f.s.snapshot().Spread
	c = status.Corrections[0]
	if status.End != afterEnd || status.Review != "no findings" || status.Coverage == nil ||
		status.Coverage.Dollars.Known != 0 || status.Coverage.Dollars.Total != 4 {
		t.Fatalf("empty latest evaluation lost on restart: %+v", status)
	}
	if c.State != window.CorrectionCompared || c.Result == nil || c.Result.Before.End != immediatelyBefore ||
		c.Result.After.End != afterEnd || c.Result.Before.Measure.Count != 3 ||
		c.Result.After.Measure.Key != hotKey("renamed.go") || c.Result.After.Measure.Count != 2 || c.Result.After.Measure.Denominator != 4 ||
		f.windowDoc().Pending != nil {
		t.Fatalf("wrong comparison: %+v, result %+v", c, c.Result)
	}

	// The earlier answer required 3/4 to revisit from its judged level of
	// 2/4. A new crossing at 2/4 after comparison must still be eligible.
	f.windowStep("unclassified", 20)
	f.reserveSpread()
	doc = f.windowDoc()
	if doc.Pending == nil || len(doc.Pending.Selected) != 1 || doc.Pending.Selected[0].Key != hotKey("renamed.go") ||
		len(doc.Corrections) != 1 || doc.Corrections[id].Result.After.End != afterEnd {
		t.Fatalf("comparison repeated or correction did not release its key: %+v", doc)
	}
}
