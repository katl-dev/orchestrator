package workitem

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/internal/spreadread"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
	"github.com/katl-dev/orchestrator/target"
)

type spreadMaterial struct{ fakeMaterial }

func (spreadMaterial) ListedMaterial(_ context.Context, issues map[int]github.Issue, _ string, _ []admission.ListedPR) (map[int]admission.Material, error) {
	// Empty text is enough to exercise the admission request without inventing
	// GitHub text or giving the fixture a second issue-admission implementation.
	return make(map[int]admission.Material, len(issues)), nil
}

func setupSpreadReview(t *testing.T) *reviewFixture {
	t.Helper()
	agents := reviewAgents()
	agents.Roles[roles.ArchitectureRole] = agents.Roles[reviewer]
	f := setupReviewWithAgents(t, agents, riskLabelConfig, "[paths]\ntests = [\"**/*_test.go\"]")
	f.repo.prs[0].HeadOID = strings.Repeat("a", 40)
	f.repo.prs[0].BaseOID = strings.Repeat("b", 40)
	f.repo.prs[0].BaseRef = "stack-parent"
	f.reviews.material = spreadMaterial{true}
	return f
}

func (f *reviewFixture) spreadLease() (controlplane.LeaseGrant, spreadread.Request) {
	f.t.Helper()
	grants := f.syncReport(controlplane.SyncReport{SupportsStructuralSpread: true}).Granted
	if len(grants) != 1 || grants[0].Kind() != controlplane.KindSpread {
		f.t.Fatalf("grants = %+v, want only a mechanical spread read", grants)
	}
	lease := grants[0]
	read := lease.Inputs.(controlplane.SpreadInputs).Request
	if lease.Role != "" || lease.Profile != "" || len(lease.Slots) != 0 || lease.StartHead != read.End {
		f.t.Fatalf("spread read carries model inputs: %+v", lease)
	}
	return lease, read
}

func (f *reviewFixture) measureSpread(files int, hunks string) spread.Head {
	f.t.Helper()
	lease, read := f.spreadLease()
	pr := f.repo.prs[0]
	if read.Merged {
		if read.End != pr.MergeOID || read.Base != "" {
			f.t.Fatalf("merge read = %+v, want squash against its parent", read)
		}
	} else if read.End != pr.HeadOID || read.Base != pr.BaseOID {
		f.t.Fatalf("head read = %+v, want checked head against its stack base", read)
	}
	head := f.fakeSpreadHead(read, files, hunks)
	result := spreadread.HeadResult{Head: head, MergeBase: defaultHead}
	if read.Prior != "" {
		result.PriorMovement = &spread.Change{Parent: read.Prior, Commit: read.End}
	}
	body, err := json.Marshal(result)
	if err != nil {
		f.t.Fatal(err)
	}
	report := read.Result(body)
	f.sync(controlplane.AttemptReport{
		ID:         lease.ID,
		Generation: lease.Generation,
		Result:     &controlplane.AttemptResult{Kind: controlplane.KindSpread, Outcome: measures.OutcomeDone, Spread: &report},
	})
	return head
}

func (f *reviewFixture) fakeSpreadHead(read spreadread.Request, files int, hunks string, accounts ...spread.DecisionAccount) spread.Head {
	f.t.Helper()
	git := func(args ...string) ([]byte, error) {
		var out strings.Builder
		switch args[0] {
		case "merge-base":
			out.WriteString(defaultHead + "\n")
		case "diff-tree", "diff":
			for i := range files {
				path := fmt.Sprintf("suite/case%d_test.go", i)
				if args[0] == "diff-tree" {
					fmt.Fprintf(&out, ":100644 100644 old new M\x00%s\x00", path)
				} else {
					fmt.Fprintf(&out, "diff --git a/%[1]s b/%[1]s\n--- a/%[1]s\n+++ b/%[1]s\n%[2]s", path, hunks)
				}
			}
		default:
			f.t.Fatalf("unexpected tree read: %q", args)
		}
		return []byte(out.String()), nil
	}
	head, err := spread.MeasureHead(git, defaultHead, read.End, read.Paths.Classify, read.Settings, accounts...)
	if err != nil {
		f.t.Fatal(err)
	}
	return head
}

const repeatedTimeout = "@@ -1 +1 @@\n-timeout = 10\n+timeout = 30\n"

func spreadLeave(id string) roles.SpreadAnswer {
	return roles.SpreadAnswer{
		Candidates: []roles.SpreadCitation{{Candidate: id, Evidence: []string{"1"}}},
		Decision:   "leave",
		Reason:     "Independent timeouts happen to agree.",
		Obligation: "Choose a timeout.",
		NextEdit:   "Each test has its own budget.",
		Cost:       "Sharing would couple test timing.",
	}
}

func spreadCorrection(title string, candidates ...spread.Candidate) roles.SpreadAnswer {
	answer := spreadLeave(candidates[0].ID)
	answer.Decision, answer.Reason = "issue", "The same fixture default is repeated."
	answer.Candidates = nil
	for _, c := range candidates {
		answer.Candidates = append(answer.Candidates, roles.SpreadCitation{Candidate: c.ID, Evidence: []string{"1", "2"}})
	}
	answer.Correction = &roles.SpreadCorrection{
		Title:      title,
		Kind:       "task",
		Planning:   "plan",
		Change:     "Move the default into the shared fixture.",
		Acceptance: "Every caller gets the same default and can override it.",
	}
	return answer
}

// A test-only head must reach spread judgment without a scout, while a
// three-path edit adds no model call. Both must still get correctness review.
func TestHeadSpreadUsesMechanicalFloor(t *testing.T) {
	for _, files := range []int{3, 4} {
		t.Run(fmt.Sprint(files), func(t *testing.T) {
			f := setupSpreadReview(t)
			f.reviewPass()
			head := f.measureSpread(files, repeatedTimeout)
			f.reviewPass()
			if files == 3 {
				f.grant(reviewer, 1)
				return
			}
			g := f.grant(roles.ArchitectureRole, 1)
			if len(head.Candidates) != 1 || g.ResultContext.Architecture.Duplicates ||
				len(g.Files[spread.ReviewEvidenceFile]) == 0 || len(g.Files["review.patch"]) == 0 {
				t.Fatalf("test-only judgment lacks the comparison or candidate: %+v", g)
			}
			f.endReview(g, rolestest.Architecture(map[string]any{"spread_answers": []roles.SpreadAnswer{spreadLeave(head.Candidates[0].ID)}}))
			f.reviewPass()
			if len(f.repo.reviewPosts) != 1 || f.repo.reviewPosts[0].Architecture == nil ||
				f.repo.reviewPosts[0].Verdict != "" || len(f.repo.reviewChecks) != 0 {
				t.Fatalf("advisory publication supplied a verdict: %+v", f.repo.reviewPosts)
			}
			f.reviewPass()
			f.grant(reviewer, 2)
		})
	}
}

// Splitting scout and spread into two demands would either discard the
// measured evidence or introduce a second model turn on the same head.
func TestHeadSpreadCombinesScoutEvidence(t *testing.T) {
	f := setupSpreadReview(t)
	pr := f.repo.prs[0]
	const scout = "The fixture constructor and the test-local constructor share a default."
	if err := RecordArchitectureScout(t.Context(), f.store, issueNumber, pr.Number, pr.HeadOID, scout); err != nil {
		t.Fatal(err)
	}
	f.reviewPass()
	head := f.measureSpread(4, repeatedTimeout)
	f.reviewPass()
	g := f.grant(roles.ArchitectureRole, 1)
	if !strings.Contains(g.Brief, scout) || !g.ResultContext.Architecture.Duplicates || len(g.ResultContext.Architecture.Candidates) != 1 {
		t.Fatalf("mixed architecture brief = %+v", g)
	}
	f.endReview(g, rolestest.Architecture(map[string]any{
		"spread_answers": []roles.SpreadAnswer{spreadLeave(head.Candidates[0].ID)},
		"instances": []map[string]any{{
			"what":       "Construct the fixture",
			"added":      roles.Location{Path: "suite/case0_test.go", Line: 1},
			"existing":   []roles.Location{{Path: "suite/case1_test.go", Line: 1}},
			"relation":   "similar",
			"risk":       "none",
			"divergence": "The fixture options differ.",
			"cost":       "A shared fixture adds options.",
			"decision":   "leave",
			"reason":     "The options vary independently.",
			"revisit":    "The fixture options become identical.",
		}},
	}))
	f.reviewPass()
	f.reviewPass()
	correctness := f.grant(reviewer, 2)
	for _, decision := range []string{"Treat the architecture decisions as settled", "Construct the fixture", "The options vary independently", "Independent timeouts happen to agree"} {
		if !strings.Contains(correctness.Brief, decision) {
			t.Fatalf("correctness brief is missing %q: %s", decision, correctness.Brief)
		}
	}
	if got := f.repo.reviewPosts; len(got) != 1 || len(got[0].Architecture.Notes) != 2 {
		t.Fatalf("expected one advisory review with both judgments: %+v", got)
	}
}

// A replacement comparison can reuse the ungranted job's generation.
func TestHeadSpreadJudgmentAppliesToReplacementComparison(t *testing.T) {
	f := setupSpreadReview(t)
	f.reviewPass()
	f.measureSpread(4, repeatedTimeout)
	f.reviewPass()
	f.repo.prs[0].BaseOID = strings.Repeat("c", 40)
	f.reviewPass()
	head := f.measureSpread(4, repeatedTimeout)
	f.reviewPass()
	g := f.grant(roles.ArchitectureRole, 1)
	id := head.Candidates[0].ID
	f.endReview(g, rolestest.Architecture(map[string]any{
		"spread_answers": []roles.SpreadAnswer{spreadCorrection("Share the fixture default", head.Candidates[0])},
	}))
	f.reviewPass()
	var record headArchitecture
	var row gateCheckRow
	if err := row.load(t.Context(), f.store, architectureKey(f.key, 42), &record); err != nil {
		t.Fatal(err)
	}
	latest := record.latest()
	if len(record.Rounds) != 2 || record.Rounds[0].Reviewer != "" || latest.Reviewer != g.ID ||
		latest.Active[id].Round != 2 || !record.hasCorrections(latest.Active) {
		t.Fatalf("replacement comparison lost its judgment: %+v", record.Rounds)
	}
}

// Head hashes and line numbers can change during a clean rebase. The approval
// still needs its re-check and the already judged edit needs no second turn.
func TestHeadSpreadCarriesOnRebaseAndRejudgesChangedEdit(t *testing.T) {
	f := setupSpreadReview(t)
	f.reviewPass()
	first := f.measureSpread(4, repeatedTimeout)
	f.reviewPass()
	g := f.grant(roles.ArchitectureRole, 1)
	f.endReview(g, rolestest.Architecture(map[string]any{"spread_answers": []roles.SpreadAnswer{spreadLeave(first.Candidates[0].ID)}}))
	f.reviewPass()
	f.reviewPass()
	approval := f.grant(reviewer, 2)
	f.endReview(approval, noReviewFindings)
	f.reviewPass()

	f.moveReviewHead(controlplane.RebaseRole, strings.Repeat("c", 40))
	f.reviewPass()
	f.measureSpread(4, strings.Replace(repeatedTimeout, "-1 +1", "-4 +6", 1))
	f.reviewPass()
	check := f.grant(rechecker, 4)
	if !strings.Contains(check.Brief, "Independent timeouts happen to agree") {
		t.Fatalf("re-check brief lost the surviving judgment: %s", check.Brief)
	}
	f.endReview(check, recheckHolds)
	f.reviewPass()
	f.reviewPass()
	f.noGrant()

	f.moveReviewHead(debugger, strings.Repeat("d", 40))
	f.reviewPass()
	changed := f.measureSpread(4, strings.Replace(repeatedTimeout, "= 30", "= 70", 1))
	f.reviewPass()
	next := f.grant(roles.ArchitectureRole, 6)
	ids := next.ResultContext.Architecture.Candidates
	if len(ids) != 1 || ids[0].ID != changed.Candidates[0].ID || ids[0].ID == first.Candidates[0].ID {
		t.Fatalf("changed edit was not offered as new evidence: %+v", ids)
	}
}

func TestHeadSpreadFailureAndLeaveKeepRiskyReview(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprint(failed), func(t *testing.T) {
			f := setupSpreadReview(t)
			f.repo.prs[0].Labels = []string{"risk/change"}
			f.reviewPass()
			head := f.measureSpread(4, repeatedTimeout)
			f.reviewPass()
			g := f.grant(roles.ArchitectureRole, 1)
			if failed {
				f.sync(controlplane.AttemptReport{
					ID:         g.ID,
					Generation: g.Generation,
					Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
				})
			} else {
				f.endReview(g, rolestest.Architecture(map[string]any{
					"spread_answers": []roles.SpreadAnswer{spreadLeave(head.Candidates[0].ID)},
				}))
			}
			f.reviewPass()
			f.reviewPass()
			review := f.grant(riskyReviewer, 2)
			if f.repo.reviewPosts[0].Architecture == nil ||
				strings.Contains(f.repo.reviewPosts[0].Architecture.Notes[0].Markdown(), "unjudged") != failed {
				t.Fatalf("wrong publication after advisory judgment: %+v", f.repo.reviewPosts)
			}
			f.endReview(review, noReviewFindings)
			f.reviewPass()
			if len(f.repo.reviewChecks) != 1 || f.repo.reviewChecks[0].Conclusion != "success" {
				t.Fatalf("only correctness should conclude the check: %+v", f.repo.reviewChecks)
			}
		})
	}
}

// A runner that cannot take the read must not leave the risky review waiting.
func TestHeadSpreadUnavailableMeasurementIsAdvisory(t *testing.T) {
	f := setupSpreadReview(t)
	f.repo.prs[0].Labels = []string{"risk/change"}
	f.reviewPass()
	f.noGrant()
	f.now = f.now.Add(spreadReadWait)
	f.reviewPass()
	f.grant(riskyReviewer, 1)
	if posts := f.repo.reviewPosts; len(posts) != 1 || posts[0].Architecture == nil ||
		!strings.Contains(posts[0].Architecture.Notes[0].Markdown(), "did not receive a runner result") || posts[0].Verdict != "" {
		t.Fatalf("measurement failure did not surface as advisory evidence: %+v", posts)
	}
}

// Advancing through a healthy paged read must renew the wait for each page.
func TestHeadSpreadMakesProgressAcrossPageDeadlines(t *testing.T) {
	f := setupSpreadReview(t)
	f.reviewPass()
	const pageCount = 7
	result := spreadread.HeadResult{Head: spread.Head{Revision: f.repo.prs[0].HeadOID}}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, bytes.Repeat([]byte(" "), (pageCount-1)*spreadread.PageBytes)...)
	for i := range pageCount {
		lease, read := f.spreadLease()
		if read.Page != i {
			t.Fatalf("requested page %d, want %d", read.Page, i)
		}
		f.now = f.now.Add(time.Minute)
		report := read.Result(data)
		f.sync(controlplane.AttemptReport{
			ID:         lease.ID,
			Generation: lease.Generation,
			Result:     &controlplane.AttemptResult{Kind: controlplane.KindSpread, Outcome: measures.OutcomeDone, Spread: &report},
		})
		f.reviewPass()
	}
	f.grant(reviewer, 1)
	if len(f.repo.reviewPosts) != 0 {
		t.Fatalf("completed measurement posted a failure: %+v", f.repo.reviewPosts)
	}
}

type spreadFilingRecorder struct {
	reviewBatchRecorder
	standing []int
	calls    []filing.SpreadReview
}

func (s *spreadFilingRecorder) File(ctx context.Context, batch filing.Batch) (filing.Result, time.Duration, error) {
	result, after, err := s.reviewBatchRecorder.File(ctx, batch)
	result.Issues = s.standing
	return result, after, err
}

func (s *spreadFilingRecorder) FileSpread(_ context.Context, source int, home github.Issue, review filing.SpreadReview) (map[string]filing.SpreadOutcome, time.Duration, error) {
	if review.ID == "" {
		return nil, 0, fmt.Errorf("spread filing needs a recorded review ID")
	}
	s.calls = append(s.calls, review)
	outcomes := make(map[string]filing.SpreadOutcome)
	for _, a := range review.Answers {
		for _, c := range a.Candidates {
			outcomes[c.Candidate] = filing.SpreadOutcome{State: filing.SpreadFiled, Issue: source + issueNumber}
		}
	}
	return outcomes, 0, nil
}

// Using the last PR head as merge evidence would file the disappeared edit,
// while dropping a grouped answer wholesale would lose the surviving repair.
func TestHeadSpreadFilesSurvivingGroupOnce(t *testing.T) {
	f := setupSpreadReview(t)
	filer := &spreadFilingRecorder{}
	f.reviews.filer = filer
	f.reviewPass()
	const second = "@@ -4 +4 @@\n-limit = 50\n+limit = 60\n"
	head := f.measureSpread(4, repeatedTimeout+second)
	if len(head.Candidates) != 2 {
		t.Fatalf("initial candidates = %+v", head.Candidates)
	}
	first := head.Candidates[slices.IndexFunc(head.Candidates, func(c spread.Candidate) bool {
		return strings.Contains(c.Sites[0].Before, "timeout")
	})]
	f.reviewPass()
	g := f.grant(roles.ArchitectureRole, 1)
	f.endReview(g, rolestest.Architecture(map[string]any{
		"summary":        "",
		"spread_answers": []roles.SpreadAnswer{spreadCorrection("Share the fixture defaults", head.Candidates...)},
	}))
	f.reviewPass()
	if posts := f.repo.reviewPosts; len(posts) != 1 || posts[0].Architecture == nil || len(posts[0].Architecture.Notes) == 0 {
		t.Fatalf("valid judgment with an empty summary was not published: %+v", posts)
	}
	f.reviewPass()
	a := f.grant(reviewer, 2)
	f.endReview(a, noReviewFindings)
	f.reviewPass()

	f.mergeReviewedPR()
	f.reviewPass()
	f.now = f.now.Add(spreadReadWait)
	f.reviewPass()
	if grants := f.syncReport(controlplane.SyncReport{SupportsStructuralSpread: true}).Granted; len(grants) != 0 {
		t.Fatalf("merge read was granted before observing the squash commit: %+v", grants)
	}
	f.reviewFollowupsRecorded(false)
	f.repo.prs[0].MergeOID = strings.Repeat("e", 40)
	f.reviewPass()
	f.now = f.now.Add(spreadReadWait)
	f.reviewPass()
	f.reviewFollowupsRecorded(false)
	lease, read := f.spreadLease()
	failed := &spreadread.Report{ID: read.ID(), Incomplete: "mirror temporarily unavailable"}
	f.sync(controlplane.AttemptReport{
		ID:         lease.ID,
		Generation: lease.Generation,
		Result:     &controlplane.AttemptResult{Kind: controlplane.KindSpread, Outcome: measures.OutcomeDone, Spread: failed},
	})
	f.reviewPass()
	f.reviewFollowupsRecorded(false)
	f.now = f.now.Add(spreadReadWait)
	f.reviews.leases = f.newLeases()
	f.leases = f.reviews.leases
	f.reviewPass()
	f.measureSpread(4, repeatedTimeout)
	f.reviews.leases = f.newLeases()
	f.leases = f.reviews.leases
	f.reviewPass()
	f.reviewPass()
	f.reviewFollowupsRecorded(true)
	if len(filer.calls) != 1 || len(filer.calls[0].Answers) != 1 {
		t.Fatalf("spread filing calls = %+v", filer.calls)
	}
	answer := filer.calls[0].Answers[0]
	if len(answer.Candidates) != 1 || answer.Candidates[0].Candidate != first.ID {
		t.Fatalf("filed answer includes missing evidence: %+v", answer)
	}
	var record headArchitecture
	var row gateCheckRow
	if err := row.load(t.Context(), f.store, architectureKey(f.key, 42), &record); err != nil {
		t.Fatal(err)
	}
	if record.Merge.Filed[1][first.ID].Issue != 49 || len(record.Rounds[0].Head.Identities[0].Key.Names(head.Revision)) != 4 {
		t.Fatalf("filing lost its standing issue or original cohort: %+v", record.Merge)
	}
}

// Checker duplicate chains can put an architectural finding in an ordinary
// follow-up's issue, even when the architectural finding owns no draft.
func TestHeadSpreadDuplicateCoverageFollowsVerifiedTarget(t *testing.T) {
	cfg, err := target.Parse([]byte(fixtureTarget))
	if err != nil {
		t.Fatal(err)
	}
	finding := findingResult{At: resultSite{Path: "defaults.go", Line: 1}, Title: "Share the default", DoneWhen: "Every caller gets the same default."}
	result, err := json.Marshal(reviewerResult{Findings: []findingResult{finding, finding, finding}})
	if err != nil {
		t.Fatal(err)
	}
	rv := Review{
		Generation:   1,
		Reviewer:     "finder",
		Checker:      "checker",
		Dispositions: []review.Disposition{review.FollowUp, review.FollowUp, review.ArchitectureFollowUp},
	}
	attempts := []controlplane.AttemptRecord{
		{ID: "finder", Result: result},
		{ID: "checker", Result: json.RawMessage(`{"checks":[{"finding":"1","holds":"yes"},{"finding":"2","holds":"yes","duplicate":"1"},{"finding":"3","holds":"yes","duplicate":"2"}]}`)},
	}
	found, checks, err := recordedReviewResults(rv, attempts)
	if err != nil {
		t.Fatal(err)
	}
	drafts, covers := reviewDrafts(cfg, rv, found, checks, nil)
	if len(drafts) != 1 || len(covers) != 1 || covers[0].draft != 1 || drafts[0].Key == "" {
		t.Fatalf("standing draft not offered for architectural coverage: %+v, %v", drafts, covers)
	}
}

// Dropping the verified correction's text with its draft loses the link to
// the work the checker cited. An author key with no standing issue cannot
// cover the correction.
func TestHeadSpreadBindsCheckerCitations(t *testing.T) {
	const authorKey = "parser-metrics"
	for _, tc := range []struct {
		name, citation, state string
		standing              []int
		wantIssue             int
		wantKey               string
	}{
		{"author draft", authorKey, "", []int{71}, 71, authorKey},
		{"unfiled author draft", authorKey, "", []int{0}, 0, ""},
		{"open issue", "#72", "OPEN", nil, 72, ""},
		{"closed issue", "#72", "CLOSED", []int{73}, 73, "review-2-finding-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupSpreadReview(t)
			generation := int64(1)
			if tc.citation == authorKey {
				f.pushAuthorFollowUp(strings.Repeat("c", 40), authorKey)
				generation++
			}
			filer := &spreadFilingRecorder{reviewBatchRecorder: reviewBatchRecorder{state: filing.Filed}, standing: tc.standing}
			if tc.state != "" {
				f.repo.blockerIssues = map[int]github.Issue{72: {Number: 72, State: tc.state}}
				filer.matches = [][]issues.Issue{{{Number: 72, Text: issues.Text{Title: "Consolidate test setup"}}}}
			}
			f.reviews.filer = filer
			f.reviewPass()
			head := f.measureSpread(4, repeatedTimeout)
			candidate := head.Candidates[0]
			f.reviewPass()
			g := f.grant(roles.ArchitectureRole, generation)
			answer := spreadCorrection("Share the fixture timeout default across integration tests", candidate)
			f.endReview(g, rolestest.Architecture(map[string]any{"spread_answers": []roles.SpreadAnswer{answer}}))
			f.reviewPass()
			finding := strings.NewReplacer(
				"Handle empty input", answer.Correction.Title,
				"Empty input succeeds.", answer.Correction.Acceptance,
				"The input fails.", answer.Correction.Change,
				"The changed parser rejects <empty> input.", strings.Join([]string{answer.Obligation, answer.NextEdit, answer.Cost, answer.Reason}, " "),
			).Replace(foundDefect)
			_, checker := f.beginRound(generation+1, finding)
			f.endReview(checker, strings.Replace(confirmedDefect, `"duplicate":null`, fmt.Sprintf(`"duplicate":%q`, tc.citation), 1))
			f.reviewPass()
			f.mergeReviewedPR()
			pr := &f.repo.prs[0]
			pr.MergeOID = strings.Repeat("e", 40)
			f.reviewPass()
			if tc.state == "OPEN" {
				// The first filing pass has already frozen the open citation.
				f.repo.blockerIssues[72] = github.Issue{Number: 72, State: "CLOSED"}
			}
			f.measureSpread(4, repeatedTimeout)
			f.reviewPass()
			f.reviewPass()
			f.reviewFollowupsRecorded(true)

			var record headArchitecture
			var row gateCheckRow
			if err := row.load(t.Context(), f.store, architectureKey(f.key, pr.Number), &record); err != nil {
				t.Fatal(err)
			}
			got := record.Merge.Filed[1][candidate.ID]
			if tc.wantIssue != 0 {
				if got.State != filing.SpreadCovered || got.Issue != tc.wantIssue || got.DuplicateKey != tc.wantKey || len(filer.calls) != 0 {
					t.Fatalf("spread coverage = %+v, wanted issue #%d with key %q; spread filing calls = %d", got, tc.wantIssue, tc.wantKey, len(filer.calls))
				}
			} else if got.State != filing.SpreadFiled || len(filer.calls) != 1 {
				t.Fatalf("uncovered spread correction = %+v, spread filing calls = %d", got, len(filer.calls))
			}
		})
	}
}

// Losing a cited author site at squash should refresh the citations and keep
// the original correction's identity when the remainder still qualifies.
func TestHeadSpreadRetainsQualifyingAuthorDecisionAtMerge(t *testing.T) {
	f := setupSpreadReview(t)
	cfg, _, _ := f.store.Target()
	read := spreadread.Request{End: f.repo.prs[0].HeadOID, Paths: cfg.SpreadPaths(), Settings: cfg.Spread}
	read.Settings.RepeatFiles = 5
	group := roles.DecisionGroup{Decision: "Choose a fixture timeout"}
	for i := range 4 {
		group.Sites = append(group.Sites, roles.DecisionSite{Path: fmt.Sprintf("suite/case%d_test.go", i), Line: 1})
	}
	account := spread.CaptureAuthorAccount([]roles.DecisionGroup{group}, func(roles.DecisionSite) string { return "timeout = 30" })
	account.Revision = read.End
	before := f.fakeSpreadHead(read, 4, repeatedTimeout, account)
	read.End = strings.Repeat("e", 40)
	after := f.fakeSpreadHead(read, 3, repeatedTimeout, spread.DecisionAccount{Revision: before.Revision, Groups: before.Decisions})
	if len(before.Candidates) != 1 || len(after.Candidates) != 1 || before.Candidates[0].ID == after.Candidates[0].ID {
		t.Fatalf("measurements need two distinct qualifying identities: %+v, %+v", before.Candidates, after.Candidates)
	}
	original := before.Candidates[0]
	judged := architectureCitation{Round: 1, Candidate: original.ID}
	prior := &architectureRound{Head: &before, Active: map[string]architectureCitation{original.ID: judged}}
	var merge spreadMerge
	merge.keepEvidence(prior, &spreadread.HeadResult{Head: after})
	currentID := after.Candidates[0].ID
	if merge.Active[currentID] != judged || len(merge.DecisionPaths[currentID]) != 3 || len(before.Identities[0].CheckedSites) != 4 {
		t.Fatalf("the squash measurement lost the original cohort, judgment or surviving paths: %+v", merge)
	}
	evidence, _ := original.Citations()
	context := &roles.ArchitectureContext{Candidates: []roles.SpreadEvidence{evidence}}
	citation := roles.SpreadCitation{Candidate: original.ID, Evidence: []string{"4", "2"}}
	refreshDecisionCitation(context, &citation, merge.DecisionPaths[currentID])
	if citation.Candidate != original.ID || len(citation.Evidence) != 2 ||
		context.Candidates[0].Sites["1"] != group.Sites[1].Path || context.Candidates[0].Sites["2"] != group.Sites[0].Path {
		t.Fatalf("expected a surviving citation and one replacement, got %+v, %+v", citation, context.Candidates)
	}
}

// A duplicate can cover a surviving correction only when its selected draft
// has a standing issue. A refused duplicate must not drop the correction.
func TestHeadSpreadBindsStandingDuplicate(t *testing.T) {
	for _, number := range []int{0, 71} {
		t.Run(fmt.Sprint(number), func(t *testing.T) {
			f := setupSpreadReview(t)
			filer := &spreadFilingRecorder{}
			f.reviews.filer = filer
			f.reviewPass()
			head := f.measureSpread(4, repeatedTimeout)
			candidate := head.Candidates[0]
			f.reviewPass()
			g := f.grant(roles.ArchitectureRole, 1)
			answer := spreadCorrection("Share the fixture default", candidate)
			f.endReview(g, rolestest.Architecture(map[string]any{
				"spread_answers": []roles.SpreadAnswer{answer},
			}))
			f.reviewPass()
			title, body, err := g.ResultContext.Architecture.RenderCorrection(answer, "Done when")
			if err != nil {
				t.Fatal(err)
			}
			drafts := []filing.Draft{{}, {Key: "review-20-finding-2", Title: title, Body: body}}
			duplicates := []spreadDuplicate{{text: reviewDraftText(drafts[1]), draft: 2}}
			filed := filing.Result{Issues: []int{70, number}}
			pr := f.repo.prs[0]
			pr.State, pr.MergeOID = "MERGED", strings.Repeat("e", 40)
			f.repo.prs[0] = pr
			pass := func(want bool) {
				t.Helper()
				got, _, err := f.reviews.fileHeadArchitecture(t.Context(), f.key, issueNumber, pr, drafts, filed, duplicates)
				if err != nil || got != want {
					t.Fatalf("spread filing completed = %t, want %t (error %v)", got, want, err)
				}
			}
			pass(false)
			f.measureSpread(4, repeatedTimeout)
			pass(true)
			pass(true)

			var record headArchitecture
			var row gateCheckRow
			if err := row.load(t.Context(), f.store, architectureKey(f.key, pr.Number), &record); err != nil {
				t.Fatal(err)
			}
			got := record.Merge.Filed[1][candidate.ID]
			if number != 0 {
				if len(filer.calls) != 0 || got.State != filing.SpreadCovered || got.Issue != number || got.DuplicateKey != drafts[1].Key {
					t.Fatalf("covered correction = %+v, spread filing calls = %d", got, len(filer.calls))
				}
			} else if len(filer.calls) != 1 || got.State != filing.SpreadFiled || got.Issue == 0 || got.DuplicateKey != "" {
				t.Fatalf("uncovered correction = %+v, spread filing calls = %d", got, len(filer.calls))
			}
		})
	}
}
