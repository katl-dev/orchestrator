package issue

import (
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Reject linking a carried review to the latest review of the same head, which
// may be of another kind or plan, in place of the one it carries.
func TestCarryReviewLinksToSourceKindAndPlan(t *testing.T) {
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	source := Review{Head: "original", Verdict: ledger.OutcomeApprove, Risky: true, PlanStarted: started}
	var d Document
	d.EditPR(70, func(p *PullRequestRecords) {
		for i, r := range []Review{
			source,
			{Head: source.Head, Verdict: ledger.OutcomeApprove, Risky: true, PlanStarted: started.Add(time.Hour)},
			{Head: source.Head, Verdict: ledger.OutcomeApprove, PlanStarted: started},
		} {
			AddRecord(&p.Reviews, r, 70, KeyMarker(KindReview, string(rune('a'+i))), RenderReview(r))
			p.Reviews[i].Display.URL = "https://gh.test/c/" + string(rune('1'+i))
		}
	})

	d.CarryReview(PushReview{PR: 70, Source: source, Note: "Rebased without conflicts."}, "rebased", KeyMarker(KindReview, "carried"))

	reviews := d.PullRequests[70].Reviews
	const want = "[review of original](https://gh.test/c/1)"
	if body := reviews[len(reviews)-1].Display.Body; !strings.Contains(body, want) {
		t.Errorf("carried comment = %q, missing %q", body, want)
	}
}
