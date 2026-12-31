package workitem

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/target"
)

type reviewBatchRecorder struct {
	batches []filing.Batch
	state   filing.State
	after   time.Duration
	err     error
}

func (r *reviewBatchRecorder) File(_ context.Context, batch filing.Batch) (filing.Result, time.Duration, error) {
	r.batches = append(r.batches, batch)
	return filing.Result{State: r.state}, r.after, r.err
}

func (*reviewBatchRecorder) Workflows(context.Context, int) (filing.IssueWorkflows, error) {
	return filing.IssueWorkflows{}, nil
}

func (f *reviewFixture) recordReviewBatches() *reviewBatchRecorder {
	r := &reviewBatchRecorder{state: filing.Filed}
	f.reviews.filer = r
	return r
}

func (f *reviewFixture) reviewFollowupsRecorded(want bool) {
	f.t.Helper()
	step := fmt.Sprintf("followups:%d", f.repo.prs[0].Number)
	got, err := f.store.StepRecorded(f.t.Context(), f.key, step)
	if err != nil || got != want {
		f.t.Fatalf("%s recorded = %t, want %t (error %v)", step, got, want, err)
	}
}

func (f *reviewFixture) mergeReviewedPR() {
	f.t.Helper()
	f.repo.prs[0].State = "MERGED"
	f.pass()
	f.pass()
	_, item := f.phase(Done)
	if !item.ClosedObserved || f.repo.state != "CLOSED" {
		f.t.Fatalf("WorkItem has not confirmed closure: %+v", item)
	}
}

func approvalWithDecision(decision string) string {
	return strings.Replace(noReviewFindings, `"open_decision":null`, fmt.Sprintf(`"open_decision":%q`, decision), 1)
}

// An approval can raise a design question without a finding or checker.
// The merged PR still supplies the source when WorkItem has finished.
func TestReviewFollowupsFileDecisionAfterIssueClosure(t *testing.T) {
	f := setupReview(t)
	f.reviewPass()
	a := f.grant(reviewer, 1)
	f.endReview(a, approvalWithDecision("  Which\n  default should apply?  "))
	f.mergeReviewedPR()
	r := f.recordReviewBatches()
	f.reviewPass()
	f.reviewPass()
	f.reviewFollowupsRecorded(true)

	if len(r.batches) != 1 {
		t.Fatalf("filing calls = %+v", r.batches)
	}
	b := r.batches[0]
	if b.Source != 42 || b.Home != issueNumber || len(b.Drafts) != 1 {
		t.Fatalf("batch = %+v", b)
	}
	d := b.Drafts[0]
	if d.Key != "review-1-decision" || d.Kind != "design" ||
		d.Title.Markdown() != "Decide: Which default should apply?" ||
		!strings.Contains(d.Body.Markdown(), "> Which\n>   default should apply?") ||
		!issues.HasSection(d.Body.Markdown(), "Done when") {
		t.Fatalf("decision draft = %+v", d)
	}
}

// Rejects retrying an all-over-limit batch or recording it as issues filed.
func TestReviewFollowupsOverReleaseLimit(t *testing.T) {
	f := setupReview(t, foundWorkConfig)
	api := f.fillReleaseFilingLimit()
	f.reviews.filer = f.filer
	f.reviewPass()
	a := f.grant(reviewer, 1)
	f.endReview(a, approvalWithDecision("Which default should apply?"))
	f.mergeReviewedPR()
	f.reviewPass()
	f.reviewPass()
	f.reviewFollowupsRecorded(true)

	events, err := f.store.Events(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	var causes []string
	for _, event := range events {
		if strings.HasPrefix(event.Cause, "review follow-ups ") {
			causes = append(causes, event.Cause)
		}
	}
	api.Mu.Lock()
	created := len(api.Created)
	api.Mu.Unlock()
	if created != 1 || !slices.Equal(causes, []string{"review follow-ups settled for #42 (1 over the release filing limit)"}) {
		t.Fatalf("follow-up causes = %v, created %d issues total", causes, created)
	}
}

// A closed but unmerged PR can reopen. Holds, conflicts and a filed batch
// with a pending watch all leave the filing unfinished.
func TestReviewFollowupsRetrySameBatchUntilSettled(t *testing.T) {
	f := setupReview(t)
	r := f.recordReviewBatches()
	_, c := f.beginRound(1, foundDefect)
	f.endReview(c, confirmedDefect)
	f.reviewPass()
	f.repo.prs[0].State = "CLOSED"
	f.reviewPass()
	f.reviewFollowupsRecorded(false)
	if len(r.batches) != 0 {
		t.Fatalf("filed for an unmerged PR: %+v", r.batches)
	}

	f.mergeReviewedPR()
	for _, pass := range []struct {
		state filing.State
		after time.Duration
		err   error
	}{
		{err: controlplane.ErrConflict},
		{state: filing.Held, after: 2 * time.Second},
		{state: filing.Filed, after: time.Second},
		{state: filing.Filed},
	} {
		r.state, r.after, r.err = pass.state, pass.after, pass.err
		got, err := f.reviews.reconcile(t.Context(), f.key)
		if want := controlplane.Sooner(interval, pass.after); err != nil || got != want {
			t.Fatalf("reconcile = (%s, %v), want (%s, nil)", got, err, want)
		}
		f.reviewFollowupsRecorded(pass.state == filing.Filed && pass.after == 0)
	}
	f.reviewPass()
	f.reviews = reviewController{newReconciler(f.store, f.leases, f.budget, f.repo, f.repo, f.material, nil)}
	f.reviews.filer = r
	f.reviewPass()
	if len(r.batches) != 4 {
		t.Fatalf("filing calls = %+v", r.batches)
	}
	for _, batch := range r.batches[1:] {
		if !reflect.DeepEqual(batch, r.batches[0]) {
			t.Fatalf("changed batch on replay: %+v, then %+v", r.batches[0], batch)
		}
	}
	drafts := r.batches[0].Drafts
	if len(drafts) != 1 || !drafts[0].Defect || drafts[0].Key != "review-1-finding-1" ||
		!strings.Contains(drafts[0].Body.Markdown(), "main.go:3") ||
		strings.Contains(drafts[0].Body.Markdown(), "runner.go:1") {
		t.Fatalf("expected the defect at the verified sites, got %+v", drafts)
	}
}

// A newer round on an unrelated head cannot displace the review of the
// merged head. A carry retains the direct review's generation and drafts.
func TestReviewFollowupsUseMergedHeadAndCarrySource(t *testing.T) {
	for _, carried := range []bool{false, true} {
		t.Run(fmt.Sprintf("carried=%t", carried), func(t *testing.T) {
			f := setupReview(t)
			f.reviewPass()
			a := f.grant(reviewer, 1)
			f.endReview(a, approvalWithDecision("Which old parser should be removed?"))
			f.reviewPass()
			f.repo.prs[0].HeadOID = "revised"
			f.reviewPass()
			a = f.grant(reviewer, 2)
			f.endReview(a, approvalWithDecision("How should empty input be handled?"))
			f.reviewPass()
			if carried {
				f.repo.prs[0].HeadOID = "rebased"
				if err := RecordReview(t.Context(), f.store, issueNumber, Review{
					Generation:  3,
					PR:          42,
					Head:        "rebased",
					CarriedFrom: 2,
					Verdict:     review.Approve,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := RecordReview(t.Context(), f.store, issueNumber, Review{
				Generation: 4,
				PR:         42,
				Head:       "unrelated",
				Verdict:    review.Approve,
			}); err != nil {
				t.Fatal(err)
			}
			f.mergeReviewedPR()
			r := f.recordReviewBatches()
			f.reviewPass()
			f.reviewFollowupsRecorded(true)
			if len(r.batches) != 1 || len(r.batches[0].Drafts) != 1 || r.batches[0].Drafts[0].Key != "review-2-decision" {
				t.Fatalf("filing calls = %+v", r.batches)
			}
		})
	}
}

// An older round identifies the PR, but recording the step before the late
// checker settles would lose the merged head's follow-up.
func TestReviewFollowupsWaitForLateChecker(t *testing.T) {
	f := setupReview(t)
	f.reviewPass()
	old := f.grant(reviewer, 1)
	f.endReview(old, noReviewFindings)
	f.reviewPass()
	f.repo.prs[0].HeadOID = "revised"
	_, c := f.beginRound(2, foundDefect)
	f.mergeReviewedPR()
	r := f.recordReviewBatches()
	f.reviewPass()
	f.reviewFollowupsRecorded(false)
	if len(r.batches) != 0 {
		t.Fatalf("filed before the checker finished: %+v", r.batches)
	}
	f.endReview(c, confirmedDefect)
	f.reviewPass()
	f.reviewPass()
	f.reviewFollowupsRecorded(true)
	if len(r.batches) != 1 || len(r.batches[0].Drafts) != 1 || r.batches[0].Drafts[0].Key != "review-2-finding-1" {
		t.Fatalf("filing calls = %+v", r.batches)
	}
}

// Dispositions drive filing even when the review rejected the change.
// Refutation, nits and blockers cannot become tasks, and rules are not bugs.
func TestReviewFollowupsUseVerifiedDispositions(t *testing.T) {
	f := setupReview(t)
	var result struct{ Findings []json.RawMessage }
	if err := json.Unmarshal([]byte(foundDefect), &result); err != nil {
		t.Fatal(err)
	}
	defect := string(result.Findings[0])
	rule := strings.Replace(defect, `"question":"defect"`, `"question":"rule"`, 1)
	nit := strings.Replace(defect, `"wrong_result"`, `"cosmetic"`, 1)
	_, c := f.beginRound(1, `{"summary":"Review.","open_decision":null,"findings":[`+
		strings.Join([]string{defect, nit, defect, rule, rule, rule}, ",")+`]}`)
	block := strings.TrimSuffix(strings.TrimPrefix(confirmedBlock(), `{"checks":[`), `]}`)
	nitCheck := strings.Replace(block, `"wrong_result"`, `"cosmetic"`, 1)
	follow := strings.Replace(block, `"ordinary"`, `"operator"`, 1)
	checks := []string{refutedDefect, nitCheck, block}
	for _, target := range []string{"1", "2", "3"} {
		checks = append(checks, strings.Replace(follow, `"duplicate":null`, fmt.Sprintf(`"duplicate":%q`, target), 1))
	}
	for i := 1; i < len(checks); i++ {
		checks[i] = strings.Replace(checks[i], `"finding":"1"`, fmt.Sprintf(`"finding":"%d"`, i+1), 1)
	}
	f.endReview(c, `{"checks":[`+strings.Join(checks, ",")+`]}`)
	f.reviewPass()
	posts := f.repo.reviewPosts
	if len(posts) != 1 || len(posts[0].Findings) != 6 || posts[0].Findings[1].Disposition != review.Nit ||
		len(posts[0].Findings[1].Edit) != 0 {
		t.Fatalf("want a published nit without line edits, got %+v", posts)
	}
	f.mergeReviewedPR()
	r := f.recordReviewBatches()
	f.reviewPass()
	if len(r.batches) != 1 || len(r.batches[0].Drafts) != 3 {
		t.Fatalf("filing calls = %+v", r.batches)
	}
	for i, d := range r.batches[0].Drafts {
		if d.Kind != "task" || d.Key != fmt.Sprintf("review-1-finding-%d", i+4) || d.Defect {
			t.Fatalf("rule follow-up draft = %+v", d)
		}
	}
	f.requirePostedFollowUps([]github.ReviewFollowUp{{Finding: 4}, {Finding: 5}, {Finding: 6}})
}

func distinctReviewFindings(count int) []findingResult {
	var findings []findingResult
	for i := 1; i <= count; i++ {
		findings = append(findings, findingResult{
			At:          resultSite{Path: fmt.Sprintf("parser%d.go", i), Line: i},
			Question:    "contract",
			Origin:      "main",
			Trigger:     "ordinary",
			Consequence: "wrong_result",
			Effect:      "Some input is rejected.",
			OnMain:      "The parser rejects the input.",
			Elsewhere:   []resultSite{},
			Evidence:    "The parser returns an error.",
			Title:       fmt.Sprintf("Fix parser %d", i),
			DoneWhen:    fmt.Sprintf("Parser %d accepts its input.", i),
		})
	}
	return findings
}

func (f *reviewFixture) fileReviewFindings(findings []findingResult, groups, duplicates map[int]string) []filing.Draft {
	f.t.Helper()
	r := f.recordReviewBatches()
	found := struct {
		Summary      string          `json:"summary"`
		OpenDecision *string         `json:"open_decision"`
		Findings     []findingResult `json:"findings"`
	}{Summary: "Review.", Findings: findings}
	body, err := json.Marshal(found)
	if err != nil {
		f.t.Fatal(err)
	}
	_, c := f.beginRound(1, string(body))
	r.state = filing.Held
	var checks []map[string]any
	for i, finding := range findings {
		check := map[string]any{
			"finding":     fmt.Sprint(i + 1),
			"holds":       "yes",
			"reason":      "The parser rejects the input.",
			"origin":      finding.Origin,
			"trigger":     finding.Trigger,
			"consequence": finding.Consequence,
			"confirmed":   finding.Elsewhere,
			"duplicate":   nil,
			"group":       nil,
		}
		if key, ok := groups[i+1]; ok {
			check["group"] = key
		}
		if duplicate, ok := duplicates[i+1]; ok {
			check["duplicate"] = duplicate
		}
		checks = append(checks, check)
	}
	body, err = json.Marshal(map[string]any{"checks": checks})
	if err != nil {
		f.t.Fatal(err)
	}
	f.endReview(c, string(body))
	f.reviewPass()
	if len(f.repo.reviewPosts) != 1 || len(r.batches) != 0 {
		f.t.Fatalf("before merge, posts = %d, filing calls = %d", len(f.repo.reviewPosts), len(r.batches))
	}
	f.mergeReviewedPR()
	f.reviewPass()
	f.reviewFollowupsRecorded(false)
	r.state = filing.Filed
	f.reviewPass()
	f.reviewPass()
	f.reviewFollowupsRecorded(true)
	if len(r.batches) != 2 || !reflect.DeepEqual(r.batches[0], r.batches[1]) {
		f.t.Fatalf("filing did not repeat the same batch: %+v", r.batches)
	}
	return r.batches[0].Drafts
}

func (f *reviewFixture) requirePostedFollowUps(want []github.ReviewFollowUp) {
	f.t.Helper()
	if posts := f.repo.reviewPosts; len(posts) != 1 || !reflect.DeepEqual(posts[0].FollowUps, want) {
		f.t.Fatalf("review posts = %+v, want follow-ups %+v", posts, want)
	}
}

func TestReviewFollowupsDoNotUseAuthorCap(t *testing.T) {
	f := setupReview(t)
	drafts := f.fileReviewFindings(distinctReviewFindings(4), nil, nil)
	if len(drafts) != 4 {
		t.Fatalf("drafts = %d, want 4", len(drafts))
	}
	f.requirePostedFollowUps([]github.ReviewFollowUp{{Finding: 1}, {Finding: 2}, {Finding: 3}, {Finding: 4}})
}

func TestReviewFollowupsResolveDuplicateChainsBeforeGrouping(t *testing.T) {
	f := setupReview(t)
	drafts := f.fileReviewFindings(distinctReviewFindings(3), map[int]string{2: "parser", 3: "parser"}, map[int]string{2: "1", 3: "2"})
	if len(drafts) != 1 || drafts[0].Key != "review-1-finding-1" ||
		strings.Contains(drafts[0].Body.Markdown(), "parser2.go") || strings.Contains(drafts[0].Body.Markdown(), "parser3.go") {
		t.Fatalf("expected only finding 1's draft, got %+v", drafts)
	}
	f.requirePostedFollowUps([]github.ReviewFollowUp{{Finding: 1}, {Finding: 2, Duplicate: 1}, {Finding: 3, Duplicate: 2}})
}

func TestReviewFollowupsIgnoreUnsupportedDuplicateMarks(t *testing.T) {
	for _, mark := range []string{"author-draft", "+1", "2", "3", "0", "99999999999999999999"} {
		t.Run(mark, func(t *testing.T) {
			cfg := target.Config{}
			cfg.Intake.RequiredSection = "Done when"
			rv := Review{Generation: 1, Dispositions: []review.Disposition{review.FollowUp, review.FollowUp}}
			found := reviewerResult{Findings: distinctReviewFindings(2)}
			planned, duplicates := planReviewFollowups(cfg, rv, found, []checkedFinding{{Holds: "yes"}, {Holds: "yes", Duplicate: mark}})
			if len(planned) != 2 || len(duplicates) != 0 {
				t.Fatalf("planned %d issues and duplicates %v, want two issues", len(planned), duplicates)
			}
		})
	}
}

func TestReviewFollowupsGroupVerifiedFacts(t *testing.T) {
	f := setupReview(t)
	cfg := strings.Replace(fixtureTarget, `options = ["p0"]`, `options = ["p0", "p1", "p2"]`, 1)
	if err := f.store.RecordTarget([]byte(cfg), defaultHead); err != nil {
		t.Fatal(err)
	}
	findings := distinctReviewFindings(4)
	findings[1].Question = "defect"
	findings[1].Elsewhere = []resultSite{{Path: "legacy/parser.go", Line: 9}}
	drafts := f.fileReviewFindings(findings, map[int]string{1: "parser", 2: "parser", 3: "parser", 4: "parser"}, map[int]string{4: "2"})
	if len(drafts) != 1 {
		t.Fatalf("drafts = %d, want 1", len(drafts))
	}
	d := drafts[0]
	body := d.Body.Markdown()
	if d.Key != "review-1-finding-1" || d.Title.Markdown() != findings[0].Title || d.Priority != "p1" || !d.Defect ||
		strings.Count(body, "**Done when:**") != 1 || !issues.HasSection(body, "Done when") ||
		!strings.Contains(body, "legacy/parser.go:9") || strings.Contains(body, "parser4.go") {
		t.Fatalf("group draft = %+v, body = %q", d, body)
	}
	for _, finding := range findings[:3] {
		if !strings.Contains(body, finding.DoneWhen) || !strings.Contains(body, fmt.Sprintf("%s:%d", finding.At.Path, finding.At.Line)) {
			t.Fatalf("group draft lacks %+v: %q", finding, body)
		}
	}
	f.requirePostedFollowUps([]github.ReviewFollowUp{
		{Finding: 1, With: []int{2, 3}},
		{Finding: 2, With: []int{1, 3}},
		{Finding: 3, With: []int{1, 2}},
		{Finding: 4, Duplicate: 2},
	})
}

func TestReviewFollowupsSplitOversizedGroupInFindingOrder(t *testing.T) {
	f := setupReview(t)
	findings := distinctReviewFindings(6)
	for i := range findings {
		findings[i].At.Path = strings.Repeat("界/@a/", 150) + findings[i].At.Path
	}
	drafts := f.fileReviewFindings(findings, map[int]string{1: "parser", 2: "parser", 4: "parser", 5: "parser", 6: "parser"}, nil)
	var keys []string
	var combined strings.Builder
	for _, d := range drafts {
		keys = append(keys, d.Key)
		body := d.Body.Markdown()
		if !utf8.ValidString(body) || utf8.RuneCountInString(body) > field.ProseCap || !issues.HasSection(body, "Done when") {
			t.Fatalf("draft %s has an invalid body (%d code points)", d.Key, utf8.RuneCountInString(body))
		}
		combined.WriteString(body)
	}
	if !slices.Equal(keys, []string{"review-1-finding-1", "review-1-finding-3", "review-1-finding-6"}) {
		t.Fatalf("wrong split or order: %v", keys)
	}
	for _, finding := range findings {
		site := field.Neutralise(fmt.Sprintf("%s:%d", finding.At.Path, finding.At.Line))
		for _, want := range []string{finding.DoneWhen, site} {
			if strings.Count(combined.String(), want) != 1 {
				t.Fatalf("expected exactly one occurrence of %q", want)
			}
		}
	}
	f.requirePostedFollowUps([]github.ReviewFollowUp{
		{Finding: 1, With: []int{2, 4, 5}, SplitFrom: []int{6}},
		{Finding: 2, With: []int{1, 4, 5}, SplitFrom: []int{6}},
		{Finding: 3},
		{Finding: 4, With: []int{1, 2, 5}, SplitFrom: []int{6}},
		{Finding: 5, With: []int{1, 2, 4}, SplitFrom: []int{6}},
		{Finding: 6, SplitFrom: []int{1, 2, 4, 5}},
	})
}

func TestReviewFollowupsKeepCriterionWhenOneFindingExceedsBodyCap(t *testing.T) {
	f := setupReview(t)
	findings := distinctReviewFindings(2)
	for i := 1; i <= 10; i++ {
		path := strings.Repeat("界/", 225) + fmt.Sprintf("legacy%d.go", i)
		findings[0].Elsewhere = append(findings[0].Elsewhere, resultSite{Path: path, Line: i})
	}
	drafts := f.fileReviewFindings(findings, map[int]string{1: "parser", 2: "parser"}, nil)
	if len(drafts) != 2 {
		t.Fatalf("drafts = %d, want 2", len(drafts))
	}
	body := drafts[0].Body.Markdown()
	if utf8.RuneCountInString(body) > field.ProseCap || !issues.HasSection(body, "Done when") ||
		!strings.Contains(body, "Parser 1 accepts its input. (Sites: `parser1.go:1`") || !strings.Contains(body, "…)") {
		t.Fatalf("oversized finding lost its criterion or excerpt: body has %d code points", utf8.RuneCountInString(body))
	}
	if !strings.Contains(drafts[1].Body.Markdown(), "Parser 2 accepts its input.") {
		t.Fatal("oversized finding consumed the next member's criterion")
	}
	f.requirePostedFollowUps([]github.ReviewFollowUp{{Finding: 1, SplitFrom: []int{2}}, {Finding: 2, SplitFrom: []int{1}}})
}

// A terminal refusal needs a checkpoint that says what happened.
func TestReviewFollowupsRecordRefusal(t *testing.T) {
	f := setupReview(t)
	f.reviewPass()
	a := f.grant(reviewer, 1)
	f.endReview(a, approvalWithDecision("Which default should apply?"))
	f.reviewPass()
	f.mergeReviewedPR()
	r := f.recordReviewBatches()
	r.state = filing.Refused
	f.reviewPass()
	f.reviewPass()
	f.reviewFollowupsRecorded(true)
	events, err := f.store.Events(t.Context(), f.key)
	if err != nil || len(r.batches) != 1 || !slices.ContainsFunc(events, func(event controlplane.Event) bool {
		return strings.Contains(event.Cause, "review follow-up filing refused for #42")
	}) {
		t.Fatalf("filing calls = %+v, events = %+v (error %v)", r.batches, events, err)
	}
}

// Full-length prose can consume the body budget or hide the acceptance
// section with a fence. The criterion and verified locations take precedence.
func TestReviewFollowupsRenderWithinBodyCap(t *testing.T) {
	f := setupReview(t)
	cfg, _, _ := f.store.Target()
	cfg.Intake.RequiredSection = "Acceptance criteria"
	cfg.Priority.Options = []string{"p0", "p1", "p2"}
	const fence = "```go\n"
	finding := findingResult{
		Title:       "Handle empty input",
		DoneWhen:    "Empty input succeeds.",
		Effect:      fence + strings.Repeat("界", field.ProseCap-len(fence)),
		Evidence:    fence + strings.Repeat("x", field.ProseCap-len(fence)),
		At:          resultSite{Path: "main.go", Line: 2},
		Disposition: review.ArchitectureFollowUp,
		Elsewhere:   []resultSite{{Path: "main.go", Line: 3}, {Path: "another.go", Line: 15}},
	}
	members := []reviewDraftMember{{number: 1, finding: finding}}
	section, count := reviewDraftSection(cfg.Intake.RequiredSection, members)
	if count != len(members) {
		t.Fatalf("fitted %d members, want %d", count, len(members))
	}
	draft := renderReviewDraft(cfg, 1, section, members)
	body := draft.Body.Markdown()
	if utf8.RuneCountInString(body) > field.ProseCap || !utf8.ValidString(body) || !issues.HasSection(body, cfg.Intake.RequiredSection) ||
		strings.Count(body, "> "+fence) != 2 || strings.Count(body, "…") != 2 || draft.Priority != "p1" {
		t.Fatalf("unexpected draft priority %q and body (%d bytes): %s", draft.Priority, len(body), body)
	}
	for _, text := range []string{"Empty input succeeds.", "main.go:2", "main.go:3", "another.go:15"} {
		if !strings.Contains(body, text) {
			t.Errorf("body is missing %q", text)
		}
	}
	decision := renderReviewDecision(cfg, 1, finding.Effect)
	if title := decision.Title.Markdown(); utf8.RuneCountInString(title) > field.LineCap || !strings.HasPrefix(title, "Decide: ") ||
		!issues.HasSection(decision.Body.Markdown(), cfg.Intake.RequiredSection) || decision.Priority != "p2" {
		t.Fatalf("unexpected long decision draft: %+v", decision)
	}
}
