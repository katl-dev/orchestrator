package control

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/window"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func correctionPR(number int, commit, branch string) github.PR {
	p := githubtest.OpenPR("checked-head", false)
	p.Number, p.State, p.Merged, p.MergeCommitSHA = number, "closed", true, commit
	p.Base.Ref, p.Head.Ref = "main", branch
	return *p
}

// Reject using the crossing's window as the baseline, counting the correction,
// deciding with three later steps, or rejudging in the comparison's evaluation.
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
		st.OtherPRs = append(st.OtherPRs, correctionPR(91, correction, "manual-correction"))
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

// Reject treating an issue's close (or an off-default work branch merge) as
// correction evidence, and reject clearing the filed level on an unmatched close.
func TestWindowUnmatchedCorrection(t *testing.T) {
	f := windowFixture(t, &scriptedReviewer{})
	f.windowStep("unclassified", 1)
	f.windowStep("unclassified", 2)
	f.windowStep("a.go", 1)
	end := f.windowStep("a.go", 2)
	f.reserveSpread()
	id := window.ID(hotKey("a.go"))
	binding := window.CorrectionID(end, id)
	f.add(github.Issue{Number: 90, State: "closed"})
	f.edit(func(st *githubtest.State) {
		pr := correctionPR(91, "off-default", issue.BranchName(90))
		pr.Base.Ref = "release"
		st.OtherPRs = append(st.OtherPRs, pr)
	})
	if err := f.s.spreadRow().Edit(func(d *window.Document) {
		d.Pending = nil
		k := d.Dispositions[id]
		k.Judge(d.Summaries[end].Selected[0].Level(), d.Settings, "filed")
		k.Issue = 90
		d.Dispositions[id] = k
		answer := windowAnswer(hotKey("a.go"), "issue")
		if d.Filed == nil {
			d.Filed = map[string]int{}
		}
		d.Filed[issue.SpreadReviewKey(answer, end)] = 90
		summary := d.Summaries[end]
		summary.Findings = nil
		summary.Answers = []roles.SpreadAnswer{answer}
		d.Summaries[end] = summary
		d.ImportedWindowCorrections = false
	}); err != nil {
		t.Fatal(err)
	}
	f.windowStep("unclassified", 3)
	f.reserveSpread()
	doc := f.windowDoc()
	k, c := doc.Dispositions[id], doc.Corrections[binding]
	if doc.Pending != nil || k.Issue != 0 || k.Next.Percent != 150 || c.State != window.CorrectionUnmatched || c.Result != nil {
		t.Fatalf("unmatched close did not retain revisit threshold: %+v %+v", k, c)
	}
}

// Reject comparing a design merge, skipping a matched draft, or treating a
// closed but unmerged task as completed implementation.
func TestWindowDesignCorrectionUsesAllTaskMerges(t *testing.T) {
	f := windowFixture(t, &scriptedReviewer{})
	now := time.Unix(1, 0).UTC()
	f.add(github.Issue{Number: 90, State: "closed"})
	f.add(github.Issue{Number: 91, State: "closed"})
	f.add(github.Issue{Number: 92, State: "open"})
	if err := f.s.store.Edit(90, func(d *issue.Document) {
		d.Ledger.Attempts = []ledger.Attempt{{Role: config.RoleDesigner, Head: "checked-head", Outcome: ledger.OutcomeDone, Started: now}}
		d.AddAttemptDrafts(90, d.Ledger.Attempts[0], []issue.Draft{{Key: "first", Kind: issue.DraftTask}, {Key: "second", Kind: issue.DraftTask}})
		d.Filed = map[int]map[string]int{90: {"first": 91, "second": 92}}
	}); err != nil {
		t.Fatal(err)
	}
	f.edit(func(st *githubtest.State) {
		st.OtherPRs = []github.PR{correctionPR(101, "design", issue.BranchName(90)), correctionPR(102, "first", issue.BranchName(91))}
	})
	positions := map[string]int{"first": 2, "finding": 3, "design": 4}
	check := func(state string, first, last int) correctionRange {
		t.Helper()
		s := correctionScan{s: f.s, positions: positions, issues: map[int]github.Issue{}, merges: map[int][]github.PR{}}
		r, err := s.rangeFor(context.Background(), 90, "finding")
		if err != nil || r.state != state || r.first != first || r.last != last || r.designPR != 101 ||
			!slices.Equal(r.tasks, []int{91, 92}) {
			t.Fatalf("range = %+v, %v", r, err)
		}
		return r
	}
	check(window.CorrectionOpen, 2, 2)
	f.edit(func(st *githubtest.State) { st.Update(92, func(i *github.Issue) { i.State = "closed" }) })
	if r := check(window.CorrectionUnmatched, 2, 2); r.detail != "partial implementation" {
		t.Fatalf("partial range %+v", r)
	}
	f.edit(func(st *githubtest.State) {
		st.OtherPRs = append(st.OtherPRs, correctionPR(103, "last", issue.BranchName(92)))
	})
	check(window.CorrectionAwaitingHistory, 2, 2)
	positions["last"] = 0
	if r := check("", 2, 0); !slices.Equal(r.prs, []int{102, 103}) {
		t.Fatalf("wrong correction PRs: %+v", r)
	}
}

// Reject treating the documentation PR as implementation, anchoring the
// comparison at the newest merge of the first task, or forgetting matched
// tasks and evidence progress when Kindling restarts. Work at the finding's
// revision is too early, but work between the finding and documentation counts.
func TestWindowDesignCorrectionStatusAfterRestart(t *testing.T) {
	for _, complete := range []bool{false, true} {
		name := "partial"
		if complete {
			name = "complete"
		}
		t.Run(name, func(t *testing.T) {
			f, id, design := filedHotWindow(t)
			revision := f.windowDoc().Corrections[id].Finding.Revision
			const firstTask, matchedTask = 91, 92
			f.add(github.Issue{Number: firstTask, State: "open"})
			f.add(github.Issue{Number: matchedTask, State: "open"})
			if err := f.s.store.Edit(design, func(d *issue.Document) {
				a := ledger.Attempt{Role: config.RoleDesigner, Head: "checked-head", Outcome: ledger.OutcomeDone, Started: time.Unix(1, 0).UTC()}
				d.Ledger.Attempts = append(d.Ledger.Attempts, a)
				d.AddAttemptDrafts(design, a, []issue.Draft{{Key: "first", Kind: issue.DraftTask}, {Key: "matched", Kind: issue.DraftTask}})
				d.Filed = map[int]map[string]int{design: {"first": firstTask, "matched": matchedTask}}
			}); err != nil {
				t.Fatal(err)
			}
			var matched string
			if complete {
				matched = f.windowStep("a.go", 19)
			}
			docs := f.windowStep("design.md", 1)
			f.edit(func(st *githubtest.State) {
				st.OtherPRs = []github.PR{
					correctionPR(100, revision, issue.BranchName(matchedTask)),
					correctionPR(101, docs, issue.BranchName(design)),
				}
			})
			f.reserveSpread()
			f.reopenStore()
			c := f.s.snapshot().Spread.Corrections[0]
			if c.State != window.CorrectionOpen || c.DesignPR != 101 || c.First != "" ||
				!slices.Equal(c.OpenTasks, []int{firstTask, matchedTask}) {
				t.Fatalf("documentation merge started comparison: %+v", c)
			}
			first := f.windowStep("a.go", 20)
			last := f.windowStep("a.go", 21)
			f.edit(func(st *githubtest.State) {
				for _, n := range []int{design, firstTask, matchedTask} {
					st.Update(n, func(i *github.Issue) { i.State = "closed" })
				}
				st.OtherPRs = append(st.OtherPRs,
					correctionPR(102, first, issue.BranchName(firstTask)),
					correctionPR(103, last, issue.BranchName(firstTask)))
				// A closing link to the documentation PR supplies no work for the task.
				st.ClosingPRs = map[int][]int{matchedTask: {101}}
				if complete {
					st.OtherPRs = append(st.OtherPRs, correctionPR(104, matched, "manual-implementation"))
					st.ClosingPRs[matchedTask] = append(st.ClosingPRs[matchedTask], 104)
				}
			})
			for range 3 {
				f.reserveSpread()
			}
			f.reopenStore()
			c = f.s.snapshot().Spread.Corrections[0]
			if !complete {
				if c.State != window.CorrectionUnmatched || c.Detail != "partial implementation" || c.First != "" || c.Result != nil {
					t.Fatalf("documentation or old work counted toward a closed task: %+v", c)
				}
				return
			}
			if c.State != window.CorrectionFilling || c.Have != 0 || c.Want != 4 || c.First != matched || c.Last != last ||
				!slices.Equal(c.Tasks, []int{firstTask, matchedTask}) || !slices.Equal(c.PullRequests, []int{104, 102, 103}) {
				t.Fatalf("wrong implementation boundaries: %+v", c)
			}
			var after string
			for i := range 4 {
				after = f.windowStep("a.go", 30+i)
				f.reserveSpread()
			}
			f.reopenStore()
			c = f.s.snapshot().Spread.Corrections[0]
			if c.State != window.CorrectionCompared || c.Result == nil || c.Result.Before.End != revision || c.Result.After.End != after ||
				f.windowDoc().Dispositions[window.ID(hotKey("a.go"))].Correction == id {
				t.Fatalf("wrong persisted comparison: %+v", c)
			}
		})
	}
}

// Reject following only window findings and using current head paths in place
// of the merge-pinned membership kept with the filed review.
func TestWindowTracksHeadCorrection(t *testing.T) {
	f := windowFixture(t, &scriptedReviewer{})
	for i := range 4 {
		f.windowStep("unclassified", i)
	}
	original := f.windowStep("source.go", 1)
	key := (spread.Key{}).WithMembers([]spread.Name{{Path: "source.go"}})
	if err := f.s.store.Edit(90, func(d *issue.Document) {
		d.Filed = map[int]map[string]int{91: {"spread-original": 92}}
		d.SpreadMerges = map[int]issue.SpreadMerge{91: {
			Revision: original,
			Cohorts:  map[string][]spread.HeadIdentity{"spread-original": {{Kind: spread.RepeatedEdit, ID: "original", Key: key}}},
		}}
	}); err != nil {
		t.Fatal(err)
	}
	f.add(github.Issue{Number: 92, State: "closed"})
	merge := f.windowStep("source.go", 2)
	f.edit(func(st *githubtest.State) {
		st.OtherPRs = []github.PR{correctionPR(93, merge, issue.BranchName(92))}
	})
	f.reserveSpread()
	for i := range 4 {
		f.windowStep("unclassified", i+10)
		// The source file qualifies for a review, which would hold the cursor.
		if err := f.s.spreadRow().Edit(func(d *window.Document) { d.Pending = nil }); err != nil {
			t.Fatal(err)
		}
		f.reserveSpread()
	}
	status := f.s.snapshot().Spread
	if status == nil || len(status.Corrections) != 1 {
		t.Fatalf("head correction absent from status: %+v", status)
	}
	c := status.Corrections[0]
	if c.Issue != 92 || c.SourcePR != 91 || c.State != window.CorrectionCompared || c.Result == nil ||
		c.Result.Before.End != original || c.Result.After.Measure == nil || c.Result.After.Measure.Key.Measure != spread.HeadRepeatSupport {
		t.Fatalf("incorrect head comparison: %+v", c)
	}
}

func filedHotWindow(t *testing.T) (*fixture, string, int) {
	t.Helper()
	f := windowFixture(t, &scriptedReviewer{results: []string{hotAnswers(map[string]string{"a.go": "issue"})}})
	for i := range 4 {
		f.windowStep("a.go", i)
	}
	f.windowPass()
	doc := f.windowDoc()
	id := doc.Dispositions[window.ID(hotKey("a.go"))].Correction
	number := doc.Corrections[id].Issue
	if number == 0 {
		t.Fatal("finding did not bind to its filed issue")
	}
	return f, id, number
}

// Reject comparing only the newest merge after a standing task closes again.
func TestWindowStandingCorrectionUsesAllMerges(t *testing.T) {
	f, id, number := filedHotWindow(t)
	before := f.windowStep("unclassified", 1)
	f.reserveSpread()
	first := f.windowStep("a.go", 10)
	f.edit(func(st *githubtest.State) {
		st.Update(number, func(i *github.Issue) { i.State = "closed" })
		st.OtherPRs = append(st.OtherPRs, correctionPR(91, first, issue.BranchName(number)))
	})
	f.reserveSpread()
	if c := f.windowDoc().Corrections[id]; c.State != window.CorrectionFilling || c.First != first {
		t.Fatalf("first merge did not begin filling: %+v", c)
	}
	f.edit(func(st *githubtest.State) { st.Update(number, func(i *github.Issue) { i.State = "open" }) })
	f.windowStep("unclassified", 2)
	f.reserveSpread()
	if c := f.windowDoc().Corrections[id]; c.State != window.CorrectionOpen {
		t.Fatalf("reopened task did not pause comparison: %+v", c)
	}
	last := f.windowStep("a.go", 11)
	f.edit(func(st *githubtest.State) {
		st.Update(number, func(i *github.Issue) { i.State = "closed" })
		st.OtherPRs = append(st.OtherPRs, correctionPR(92, last, issue.BranchName(number)))
	})
	f.reserveSpread()
	for i := range 3 {
		f.windowStep("unclassified", 3+i)
		f.reserveSpread()
	}
	if c := f.windowDoc().Corrections[id]; c.State != window.CorrectionFilling || c.Have != 3 || c.Result != nil {
		t.Fatalf("after window counted changes at or before the last merge: %+v", c)
	}
	after := f.windowStep("unclassified", 6)
	f.reserveSpread()
	c := f.s.snapshot().Spread.Corrections[0]
	if c.State != window.CorrectionCompared || c.First != first || c.Last != last || len(c.Tasks) != 0 ||
		!slices.Equal(c.PullRequests, []int{91, 92}) || c.Result == nil ||
		c.Result.Before.End != before || c.Result.After.End != after {
		t.Fatalf("wrong standing issue comparison: %+v, result %+v", c, c.Result)
	}
}

// Reject counting pre-finding merges for a standing task or sharing its range
// across findings on opposite sides of a merge.
func TestWindowStandingCorrectionSeparatesFindingRevisions(t *testing.T) {
	f, id, number := filedHotWindow(t)
	first := f.windowStep("a.go", 10)
	revision := f.windowStep("unclassified", 1)
	last := f.windowStep("a.go", 11)
	laterID := window.CorrectionID(revision, window.ID(hotKey("a.go")))
	if err := f.s.spreadRow().Edit(func(d *window.Document) {
		later := d.Corrections[id]
		later.Finding.Revision = revision
		d.Corrections[laterID] = later
	}); err != nil {
		t.Fatal(err)
	}
	f.edit(func(st *githubtest.State) {
		st.Update(number, func(i *github.Issue) { i.State = "closed" })
		st.OtherPRs = append(st.OtherPRs,
			correctionPR(91, first, issue.BranchName(number)),
			correctionPR(92, last, issue.BranchName(number)))
	})
	f.reserveSpread()
	doc := f.windowDoc()
	early, later := doc.Corrections[id], doc.Corrections[laterID]
	if early.First != first || early.Last != last || !slices.Equal(early.PullRequests, []int{91, 92}) ||
		later.First != last || later.Last != last || !slices.Equal(later.PullRequests, []int{92}) {
		t.Fatalf("wrong ranges for one issue's two findings: early %+v, later %+v", early, later)
	}
}

// Reject settling on the first merge when the second lands between the mirror
// read and the GitHub read, even with a full after window for the first merge.
func TestWindowCorrectionWaitsForMirror(t *testing.T) {
	f, id, number := filedHotWindow(t)
	first := f.windowStep("a.go", 10)
	f.reserveSpread()
	for i := range 4 {
		f.windowStep("unclassified", i)
		f.reserveSpread()
	}
	doc := f.windowDoc()
	raw, err := f.s.HistoryGit(t.Context())("rev-list", "--first-parent", doc.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	history := strings.Fields(string(raw))

	merge := f.windowStep("a.go", 4)
	f.edit(func(st *githubtest.State) {
		st.Update(number, func(i *github.Issue) { i.State = "closed" })
		st.OtherPRs = append(st.OtherPRs,
			correctionPR(91, first, issue.BranchName(number)),
			correctionPR(92, merge, issue.BranchName(number)))
	})
	if err := f.s.observeCorrections(t.Context(), &doc, history, doc.Cursor, doc.Settings, doc.Paths); err != nil {
		t.Fatal(err)
	}
	if c := doc.Corrections[id]; c.State != window.CorrectionAwaitingHistory || c.Result != nil {
		t.Fatalf("stale snapshot settled the correction: %+v", c)
	}
	if err := f.s.spreadRow().Edit(func(d *window.Document) { d.Corrections = doc.Corrections }); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	f.reserveSpread()
	if c := f.windowDoc().Corrections[id]; c.State != window.CorrectionFilling || c.First != first || c.Last != merge {
		t.Fatalf("fresh mirror did not match the correction: %+v", c)
	}
	for i := range 4 {
		f.windowStep("unclassified", 10+i)
		f.reserveSpread()
	}
	if c := f.windowDoc().Corrections[id]; c.State != window.CorrectionCompared || c.Result == nil {
		t.Fatalf("correction was never compared: %+v", c)
	}
}

// Reject holding the finding forever when no full before window exists.
func TestWindowCorrectionMissingEvidenceReleasesCoverage(t *testing.T) {
	f, id, number := filedHotWindow(t)
	merge := f.windowStep("a.go", 4)
	f.edit(func(st *githubtest.State) {
		st.Update(number, func(i *github.Issue) { i.State = "closed" })
		st.OtherPRs = append(st.OtherPRs, correctionPR(91, merge, issue.BranchName(number)))
	})
	f.configure(func(c *config.Config) { c.Spread.Window = 6 })
	f.windowStep("a.go", 5)
	f.reserveSpread()

	doc := f.windowDoc()
	c := doc.Corrections[id]
	disposition := doc.Dispositions[window.ID(hotKey("a.go"))]
	if c.State != window.CorrectionMissing || c.Detail != "insufficient first-parent history before correction" ||
		c.Want != 0 || c.Result != nil || disposition.Issue != 0 || disposition.Correction != "" {
		t.Fatalf("missing comparison kept coverage or progress: %+v %+v", c, disposition)
	}
	f.reopenStore()
	f.windowStep("a.go", 6)
	f.reserveSpread()
	doc = f.windowDoc()
	if doc.Pending == nil || len(doc.Pending.Selected) != 1 || doc.Pending.Selected[0].Key != hotKey("a.go") ||
		doc.Corrections[id].State != window.CorrectionMissing {
		t.Fatalf("missing evidence disappeared or kept the key suppressed: %+v", doc)
	}
}

// Reject waiting indefinitely for a default-branch merge absent from two
// consecutive mirror snapshots.
func TestWindowCorrectionMergeMissingFromHistory(t *testing.T) {
	f, id, number := filedHotWindow(t)
	f.edit(func(st *githubtest.State) {
		st.Update(number, func(i *github.Issue) { i.State = "closed" })
		st.OtherPRs = append(st.OtherPRs, correctionPR(91, "missing-default-commit", issue.BranchName(number)))
	})
	f.windowStep("a.go", 4)
	f.reserveSpread()
	if doc := f.windowDoc(); doc.Corrections[id].State != window.CorrectionAwaitingHistory || doc.Pending != nil {
		t.Fatalf("missing commit settled before another fetch: %+v", doc.Corrections[id])
	}
	f.windowStep("a.go", 5)
	f.reserveSpread()
	doc := f.windowDoc()
	k, c := doc.Dispositions[window.ID(hotKey("a.go"))], doc.Corrections[id]
	if c.State != window.CorrectionMissing || k.Issue != 0 || k.Correction != "" {
		t.Fatalf("missing commit kept coverage: %+v %+v", c, k)
	}
}

// Reject keeping a filed level across an incomparable window or path-class
// change, while preserving coverage until its issue closes.
func TestWindowCorrectionResetKeepsLinkOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*config.Config)
	}{
		{"window size", func(c *config.Config) { c.Spread.Window = 5 }},
		{"path classes", func(c *config.Config) { c.Architecture.Docs = append(c.Architecture.Docs, "manual.txt") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, id, number := filedHotWindow(t)
			f.configure(tc.change)
			f.windowStep("a.go", 4)
			f.reserveSpread()
			doc := f.windowDoc()
			k := doc.Dispositions[window.ID(hotKey("a.go"))]
			if doc.Pending != nil || k.Issue != number || k.Correction != id || k.Judged != (spread.Level{}) ||
				k.Next != (spread.Level{}) {
				t.Fatalf("reset did not preserve only the link: %+v", k)
			}
			f.edit(func(st *githubtest.State) { st.Update(number, func(i *github.Issue) { i.State = "closed" }) })
			f.windowStep("a.go", 5)
			f.reserveSpread()
			doc = f.windowDoc()
			if doc.Pending == nil || len(doc.Pending.Selected) != 1 || doc.Pending.Selected[0].Key != hotKey("a.go") ||
				doc.Corrections[id].State != window.CorrectionUnmatched {
				t.Fatalf("unmatched close reused an old level: %+v", doc)
			}
		})
	}
}
