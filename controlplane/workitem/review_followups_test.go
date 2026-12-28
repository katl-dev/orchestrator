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
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/review"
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
					Generation: 3, PR: 42, Head: "rebased", CarriedFrom: 2, Verdict: review.Approve,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := RecordReview(t.Context(), f.store, issueNumber, Review{
				Generation: 4, PR: 42, Head: "unrelated", Verdict: review.Approve,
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
	nit = strings.Replace(nit, `"edit":null`, `"edit":[{"at":{"path":"main.go","line":2},"text":null,"replace":["// note"]}]`, 1)
	_, c := f.beginRound(1, `{"summary":"Review.","open_decision":null,"findings":[`+
		strings.Join([]string{defect, nit, defect, rule}, ",")+`]}`)
	block := strings.TrimSuffix(strings.TrimPrefix(confirmedBlock(), `{"checks":[`), `]}`)
	nitCheck := strings.Replace(block, `"wrong_result"`, `"cosmetic"`, 1)
	follow := strings.Replace(block, `"ordinary"`, `"operator"`, 1)
	checks := []string{refutedDefect, nitCheck, block, follow}
	for i := 1; i < len(checks); i++ {
		checks[i] = strings.Replace(checks[i], `"finding":"1"`, fmt.Sprintf(`"finding":"%d"`, i+1), 1)
	}
	f.endReview(c, `{"checks":[`+strings.Join(checks, ",")+`]}`)
	f.reviewPass()
	f.mergeReviewedPR()
	r := f.recordReviewBatches()
	f.reviewPass()
	if len(r.batches) != 1 || len(r.batches[0].Drafts) != 1 {
		t.Fatalf("filing calls = %+v", r.batches)
	}
	if d := r.batches[0].Drafts[0]; d.Kind != "task" || d.Key != "review-1-finding-4" || d.Defect {
		t.Fatalf("rule follow-up draft = %+v", d)
	}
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
		Title: "Handle empty input", DoneWhen: "Empty input succeeds.",
		Effect:   fence + strings.Repeat("界", field.ProseCap-len(fence)),
		Evidence: fence + strings.Repeat("x", field.ProseCap-len(fence)),
		At:       resultSite{Path: "main.go", Line: 2}, Disposition: review.ArchitectureFollowUp,
		Elsewhere: []resultSite{{Path: "main.go", Line: 3}, {Path: "another.go", Line: 15}},
	}
	draft := renderReviewDraft(cfg, 1, 1, finding)
	body := draft.Body.Markdown()
	if len(body) > field.ProseCap || !utf8.ValidString(body) || !issues.HasSection(body, cfg.Intake.RequiredSection) ||
		strings.Count(body, "> "+fence) != 2 || strings.Count(body, "…") != 2 || draft.Priority != "p1" {
		t.Fatalf("unexpected draft priority %q and body (%d bytes): %s", draft.Priority, len(body), body)
	}
	for _, text := range []string{"Empty input succeeds.", "main.go:2", "main.go:3", "another.go:15"} {
		if !strings.Contains(body, text) {
			t.Errorf("body is missing %q", text)
		}
	}
	decision := renderReviewDecision(cfg, 1, finding.Effect)
	if title := decision.Title.Markdown(); len(title) > field.LineCap || !strings.HasPrefix(title, "Decide: ") ||
		!issues.HasSection(decision.Body.Markdown(), cfg.Intake.RequiredSection) || decision.Priority != "p2" {
		t.Fatalf("unexpected long decision draft: %+v", decision)
	}
}
