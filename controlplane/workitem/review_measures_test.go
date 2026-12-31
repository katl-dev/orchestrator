package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

type measureCorpus struct {
	issues map[int]github.Issue
	prs    map[int]github.PR
}

func (c measureCorpus) Snapshot(context.Context) (map[int]github.Issue, map[int]github.PR, error) {
	return c.issues, c.prs, nil
}

// Rejects treating verdicts as author rounds, grouping by PR alone, counting
// a carried review, losing its source profiles, and rederiving dispositions.
func TestReviewMeasuresFromStore(t *testing.T) {
	ctx := t.Context()
	store := fixtureStore(t)
	if err := store.RecordTarget([]byte(fixtureTarget+"\n[work]\nreview_rounds = 2\n"), defaultHead); err != nil {
		t.Fatal(err)
	}
	const (
		finderA  = "fixture/finder-a/high"
		finderB  = "fixture/finder-b/high"
		checkerA = "fixture/checker-a/low"
		checkerB = "fixture/checker-b/low"
	)
	attempt := func(issue int, role, profile string) controlplane.AttemptRecord {
		t.Helper()
		a, err := store.GrantAttempt(ctx, controlplane.Grant{
			WorkItem: controlplane.IssueKey(issue).ID,
			Role:     role,
			Profile:  profile,
			Runner:   "worker",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, apply, err := store.EndAttempt(ctx, a.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone}); err != nil || !apply {
			t.Fatalf("end %s attempt: apply = %t, error = %v", role, apply, err)
		}
		if settled, err := store.SettleApplied(ctx, a.ID); err != nil || !settled {
			t.Fatalf("settle %s attempt: settled = %t, error = %v", role, settled, err)
		}
		return a
	}
	plan := func(issue int) int64 {
		t.Helper()
		a := attempt(issue, planner, finderA)
		if err := RecordPlan(ctx, store, issue, Plan{Generation: a.Generation, Text: "Keep the parser strict."}); err != nil {
			t.Fatal(err)
		}
		return a.Generation
	}
	round := func(issue int, rv Review, finder, verifier string) Review {
		t.Helper()
		a := attempt(issue, riskyReviewer, finder)
		rv.Generation, rv.Reviewer, rv.Risky = a.Generation, a.ID, true
		if verifier != "" {
			rv.Checker = attempt(issue, checker, verifier).ID
		}
		if err := RecordReview(ctx, store, issue, rv); err != nil {
			t.Fatal(err)
		}
		return rv
	}
	triage := func(issue int, action string) {
		t.Helper()
		a := attempt(issue, triager, finderA)
		if err := recordTriageDecision(ctx, store, issue, triageDecision{
			Generation: a.Generation,
			Result:     json.RawMessage(fmt.Sprintf(`{"action":%q}`, action)),
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, issue := range []int{7, 8, 9, 10, 11} {
		writeSpendItem(t, store, itemRecord{Issue: issue})
	}

	plan(7)
	round(7, Review{PR: 42, Head: "first", Verdict: review.Changes}, finderA, "")
	round(7, Review{PR: 42, Head: "first", Verdict: review.Changes}, finderA, "")
	mergedPlan := plan(7)
	corrected := recordedFinding{
		Reported:            reportedFindingFacts{Question: review.Defect, Origin: review.Change, Trigger: review.Ordinary, Consequence: review.WrongResult},
		Checked:             &checkedFindingFacts{Origin: review.Change, Trigger: review.Operator, Consequence: review.WrongResult},
		Holds:               true,
		ReportedDisposition: review.Block,
		CheckedDisposition:  review.FollowUp,
	}
	caught := round(7, Review{PR: 42, Head: "corrected", Verdict: review.Approve, Findings: []recordedFinding{corrected}}, finderA, checkerA)
	round(7, Review{PR: 42, Head: "legacy", Verdict: review.Approve, Dispositions: []review.Disposition{review.FollowUp}}, finderA, checkerA)
	round(7, Review{PR: 42, Head: "clean", Verdict: review.Approve, Findings: []recordedFinding{}}, finderA, "")
	// The same facts would yield two follow-ups today. Count the recorded nit.
	stored := recordedFinding{
		Reported:            reportedFindingFacts{Question: review.Defect, Origin: review.Change, Trigger: review.Operator, Consequence: review.WrongResult},
		Checked:             &checkedFindingFacts{Origin: review.Change, Trigger: review.Operator, Consequence: review.WrongResult},
		Holds:               true,
		ReportedDisposition: review.FollowUp,
		CheckedDisposition:  review.Nit,
	}
	approval := round(7, Review{PR: 42, Head: "approved", Verdict: review.Approve, Findings: []recordedFinding{stored}}, finderB, checkerB)
	carry := attempt(7, rechecker, checkerA)
	if err := RecordReview(ctx, store, 7, Review{
		Generation:  carry.Generation,
		PR:          42,
		Head:        "rebased",
		Verdict:     review.Approve,
		Risky:       true,
		CarriedFrom: approval.Generation,
	}); err != nil {
		t.Fatal(err)
	}
	mergedAt := time.Now()
	// A later review of the merging head cannot replace the timely carry.
	round(7, Review{PR: 42, Head: "rebased", Verdict: review.Approve, Findings: []recordedFinding{}}, finderA, "")

	closedPlan := plan(8)
	promoted := corrected
	promoted.Reported.Trigger = review.Operator
	promoted.Checked = &checkedFindingFacts{Origin: review.Change, Trigger: review.Ordinary, Consequence: review.WrongResult}
	promoted.ReportedDisposition, promoted.CheckedDisposition = review.FollowUp, review.Block
	round(8, Review{PR: 43, Head: "blocked", Verdict: review.Changes, Findings: []recordedFinding{promoted}}, finderA, checkerA)
	attempt(8, implementer, finderA)
	round(8, Review{PR: 43, Head: "clean", Verdict: review.Approve, Findings: []recordedFinding{}}, finderA, "")

	limit := func(issue, pr int) (int64, Review) {
		t.Helper()
		generation := plan(issue)
		round(issue, Review{PR: pr, Head: "blocked", Verdict: review.Changes}, finderA, "")
		attempt(issue, implementer, finderA)
		return generation, round(issue, Review{PR: pr, Head: "still-blocked", Verdict: review.Changes}, finderA, "")
	}
	heldPlan, stop := limit(9, 44)
	holdGitHub := holdtest.NewGitHub()
	holds, err := decisions.New(store, holdGitHub, nil, decisions.Config{Prefix: "seter"})
	if err != nil {
		t.Fatal(err)
	}
	request := (workStop{review: stop, reviewWhat: "The reviews reached the round limit."}).holdRequest(9)
	for range 6 {
		if _, _, err := holds.Hold(ctx, request); err != nil {
			t.Fatal(err)
		}
	}
	delete(holdGitHub.IssueLabels, 9)
	if state, _, err := holds.PollHold(ctx, 9, request.Category, request.Cause); err != nil || state != decisions.Released {
		t.Fatalf("release hold: state = %s, error = %v", state, err)
	}
	triage(9, "replace")
	triagedPlan, _ := limit(10, 45)
	triage(10, "split")
	plan(10)
	designPlan := plan(11)
	round(11, Review{PR: 46, Head: "needs-design", Verdict: review.Design, Findings: []recordedFinding{}}, finderB, "")
	plan(11)
	triage(11, "replace")

	now := mergedAt.Add(100 * 24 * time.Hour)
	bug := map[string]github.Attribution{"bug": {}}
	records, err := ReviewMeasures(store, measureCorpus{
		prs: map[int]github.PR{
			42: {Number: 42, State: "MERGED", HeadOID: "rebased", MergedAt: mergedAt},
			43: {Number: 43, State: "CLOSED", HeadOID: "clean"},
			46: {Number: 46, State: "CLOSED", HeadOID: "needs-design"},
		},
		issues: map[int]github.Issue{
			21: {Number: 21, Labels: bug, Body: "**Introduced by:** #42", CreatedAt: mergedAt},
			22: {Number: 22, Body: "**Introduced by:** #42", CreatedAt: mergedAt},
			23: {Number: 23, Labels: bug, Body: "Reproduced the defect introduced by #42.", CreatedAt: mergedAt},
		},
	})(ctx)
	if err != nil {
		t.Fatal(err)
	}
	exporter := measures.NewExporter()
	if err := exporter.Update(measures.Records{Reviews: records}, now); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	exporter.Handler().ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("scrape returned %d: %s", response.Code, response.Body)
	}
	body := response.Body.String()
	check := func(format string, args ...any) {
		t.Helper()
		line := "katl_orchestrator_review_" + fmt.Sprintf(format, args...)
		if !strings.Contains(body, "\n"+line+"\n") {
			t.Errorf("scrape missing %s", line)
		}
	}
	for _, group := range []struct{ by, profile string }{{"finder", finderA}, {"checker", checkerA}} {
		check(`merged_sequence_rounds{by=%q,profile=%q,role=%q} 5`, group.by, group.profile, riskyReviewer)
		check(`sequences{by=%q,end="merged",profile=%q,role=%q} 1`, group.by, group.profile, riskyReviewer)
		check(`sequences{by=%q,end="closed",profile=%q,role=%q} 1`, group.by, group.profile, riskyReviewer)
		check(`findings{by=%q,holds="true",profile=%q,role=%q} 2`, group.by, group.profile, riskyReviewer)
		check(`findings{by=%q,holds="false",profile=%q,role=%q} 0`, group.by, group.profile, riskyReviewer)
		check(`corrected_findings{by=%q,field="trigger",profile=%q,role=%q} 2`, group.by, group.profile, riskyReviewer)
		check(`corrected_findings{by=%q,field="origin",profile=%q,role=%q} 0`, group.by, group.profile, riskyReviewer)
		check(`disposition_changes{by=%q,direction="block_to_non_block",profile=%q,role=%q} 1`, group.by, group.profile, riskyReviewer)
		check(`disposition_changes{by=%q,direction="non_block_to_block",profile=%q,role=%q} 1`, group.by, group.profile, riskyReviewer)
	}
	check(`sequences{by="finder",end="round_limit",profile=%q,role=%q} 2`, finderA, riskyReviewer)
	check(`sequences{by="finder",end="round_limit",profile=%q,role=%q} 0`, finderB, riskyReviewer)
	check(`sequences{by="finder",end="design",profile=%q,role=%q} 1`, finderB, riskyReviewer)
	for _, group := range []struct{ by, profile string }{{"finder", finderB}, {"checker", checkerB}} {
		check(`findings{by=%q,holds="true",profile=%q,role=%q} 1`, group.by, group.profile, riskyReviewer)
		check(`disposition_changes{by=%q,direction="other",profile=%q,role=%q} 1`, group.by, group.profile, riskyReviewer)
		check(`risky_changes{by=%q,profile=%q} 1`, group.by, group.profile)
		check(`escaped_defects{by=%q,profile=%q} 1`, group.by, group.profile)
	}

	const sequence = `sequence{checker=%q,end=%q,finder=%q,issue=%q,plan="%d",pr=%q,profile_changed="%t",role=%q,triage=%q} %d`
	check(sequence, checkerA, "merged", finderA, "7", mergedPlan, "42", true, riskyReviewer, "", 5)
	check(sequence, checkerA, "closed", finderA, "8", closedPlan, "43", false, riskyReviewer, "", 2)
	check(sequence, "", "round_limit", finderA, "9", heldPlan, "44", false, riskyReviewer, "action-needed", 2)
	check(sequence, "", "round_limit", finderA, "10", triagedPlan, "45", false, riskyReviewer, "split", 2)
	check(sequence, "", "design", finderB, "11", designPlan, "46", false, riskyReviewer, "plan", 1)
	check(`counted_findings{block_to_non_block="1",checker=%q,consequence="",elsewhere="",finder=%q,findings="1",non_block_to_block="",origin="",other="",pr="42",refuted="",review="%d",role=%q,trigger="1"} 1`, checkerA, finderA, caught.Generation, riskyReviewer)
	check(`counted_findings{block_to_non_block="",checker=%q,consequence="",elsewhere="",finder=%q,findings="1",non_block_to_block="",origin="",other="1",pr="42",refuted="",review="%d",role=%q,trigger=""} 1`, checkerB, finderB, approval.Generation, riskyReviewer)
	check(`risky_change{checker=%q,defects="21",finder=%q,pr="42"} 1`, checkerB, finderB)
	for _, list := range []struct {
		name string
		rows int
	}{{"sequence", 5}, {"counted_findings", 3}, {"risky_change", 1}} {
		if got := strings.Count(body, "\nkatl_orchestrator_review_"+list.name+"{"); got != list.rows {
			t.Errorf("%s rows = %d, want %d", list.name, got, list.rows)
		}
	}
}

// GitHub can report the same whole second in which the store recorded the
// approval. Comparing the nanosecond timestamp directly would drop both profiles.
func TestReviewMeasuresIncludeApprovalInMergeSecond(t *testing.T) {
	f := setupReview(t, "[risk]\nlabel = \"risk/change\"")
	f.repo.prs[0].Labels = []string{"risk/change"}
	finder, checker := f.beginRound(1, foundDefect)
	f.endReview(checker, confirmedDefect)
	f.reviewPass()

	ctx := t.Context()
	events, err := f.store.Events(ctx, reviewKey(f.key, finder.Generation))
	if err != nil || len(events) == 0 {
		t.Fatalf("read approval events: %v, %v", events, err)
	}
	f.repo.prs[0].MergedAt = events[0].RecordedAt.Truncate(time.Second)
	f.mergeReviewedPR()
	pr := f.repo.prs[0]
	records, err := ReviewMeasures(f.store, measureCorpus{prs: map[int]github.PR{pr.Number: pr}})(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := measures.RiskyMerge{
		PR:             pr.Number,
		Merged:         pr.MergedAt,
		ReviewProfiles: measures.ReviewProfiles{Finder: finder.Profile, Checker: checker.Profile},
	}
	if len(records.RiskyMerges) != 1 || records.RiskyMerges[0] != want {
		t.Errorf("risky merges = %+v, want %+v", records.RiskyMerges, want)
	}
}

// A checker that approves after a manual merge may still produce follow-ups,
// but its review did not cover the change when it shipped.
func TestReviewMeasuresExcludeLateApproval(t *testing.T) {
	f := setupReview(t, "[risk]\nlabel = \"risk/change\"")
	f.repo.prs[0].Labels = []string{"risk/change"}
	_, c := f.beginRound(1, foundDefect)
	f.repo.prs[0].MergedAt = time.Now()
	f.mergeReviewedPR()
	f.recordReviewBatches()
	f.endReview(c, confirmedDefect)
	f.reviewPass()
	rounds := f.recordedRounds()
	if len(rounds) != 1 || !rounds[0].Risky || rounds[0].Verdict != review.Approve {
		t.Fatalf("expected a late risky approval, got %+v", rounds)
	}
	pr := f.repo.prs[0]
	records, err := ReviewMeasures(f.store, measureCorpus{prs: map[int]github.PR{pr.Number: pr}})(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(records.RiskyMerges) != 0 {
		t.Errorf("risky merges = %+v, want no attribution from the late approval", records.RiskyMerges)
	}
}
