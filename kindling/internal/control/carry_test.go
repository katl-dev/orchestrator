package control

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject carrying the review only after the original rebase job pushes.
func TestCancelledCleanRebasePushCarriesReview(t *testing.T) {
	f := newSerialFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.setSlots(1)
	h := &scriptedReviewer{}
	f.fakeDelivery(h)
	from := f.approvedPR(write(t, "file.txt"))
	f.clearReviews()
	source := issue.Review{Head: from, Profile: "two/d/low", Verdict: ledger.OutcomeApprove, Summary: "The queue change preserves work."}
	f.seedReview(source)
	f.repo.Commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
	f.edit(func(st *githubtest.State) { st.Behind, st.TrackPR = 1, true })

	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if o.Review == nil || o.Review.Head != from || o.Rereview {
		t.Fatalf("rebase setup did not select the review of %s: %+v", from, o.Review)
	}
	marker, log := f.stallPush(false)
	gitwstest.CancelAt(t, marker, nil, func(ctx context.Context) error {
		return runRebase(f.s, ctx, jobOf(o), o, decide.Action{})
	})
	doc := f.document()
	head, pending := doc.PendingHead()
	if !pending || doc.Push.Carry == nil || head == from || f.issueBranchHead() != from {
		t.Fatalf("interrupted rebase did not stage a review and a new head: push = %+v, head = %q", doc.Push, head)
	}

	t.Setenv("KINDLING_TEST_PUSH_STALL", "")
	f.reopenStore()
	f.must()
	if got := f.issueBranchHead(); got != head || f.document().Push != nil {
		t.Fatalf("recovered branch = %q, want settled rebase at %s", got, head)
	}
	f.edit(func(st *githubtest.State) { st.Behind, st.CIStatus = 0, "in_progress" })
	f.must()
	f.s.inflight.Wait()

	reviews := f.document().PullRequests[70].Reviews
	if len(reviews) != 2 || len(h.specs) != 0 {
		t.Fatalf("got %d review records and %d agent launches, want original and carried reviews only", len(reviews), len(h.specs))
	}
	carried := reviews[1]
	if carried.Value.Head != head || carried.Value.Verdict != source.Verdict || carried.Display.URL == "" {
		t.Fatalf("carried record = %+v, want published %s review at %s", carried, source.Verdict, head)
	}
	requirePushes(t, log, head, 2)
}

func TestCleanRebasesCarryReviewWithoutRepeatingIt(t *testing.T) {
	f := newFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.fakeDelivery(deliveryHarness{})
	from := f.approvedPR(write(t, "file.txt"))
	f.clearReviews()
	source := issue.Review{
		Head:    from,
		Profile: "one/a/low",
		Verdict: ledger.OutcomeApprove,
		Summary: "The change preserves the issue graph.",
		Findings: []issue.Finding{
			{Path: "file.txt", Line: 1, Severity: issue.SeverityNit, Body: "Use a more specific example."},
			jobstest.FollowUpAt("file.txt", 2, filingtest.TableDraft()),
		},
	}
	f.seedReview(source)
	original := f.document().PullRequests[70].Reviews[0].Display.URL
	if original == "" {
		t.Fatal("seeded review has no comment URL")
	}

	ctx := context.Background()
	rebase := func(baseContent string) issue.Display {
		t.Helper()
		f.repo.Commit("main", map[string]string{"base.txt": baseContent}, "move base")
		o, err := f.s.reader.Read(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		if err := runRebase(f.s, ctx, jobOf(o), o, decide.Action{}); err != nil {
			t.Fatal(err)
		}
		head := f.repo.Run(f.repo.Origin, "rev-parse", "refs/heads/"+issue.BranchName(7))
		if head == o.PR.Head.SHA {
			t.Fatal("rebase did not move the remote head")
		}
		f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })

		reviews := f.document().PullRequests[70].Reviews
		carried := reviews[len(reviews)-1]
		if carried.Value.Head != head || carried.Value.Verdict != source.Verdict || carried.Value.Summary != source.Summary ||
			!reflect.DeepEqual(carried.Value.Findings, source.Findings) {
			t.Fatalf("carried review = %+v, want review %+v at %s", carried.Value, source, head)
		}
		header := fmt.Sprintf("**Kindling review** of %s by `one/a/low`: **approve**\n", head[:12])
		link := fmt.Sprintf("[review of %s](%s)", from[:12], original)
		for _, want := range []string{header, "Carried over from " + o.PR.Head.SHA[:12], link} {
			if !strings.Contains(carried.Display.Body, want) {
				t.Errorf("carried comment = %q, missing %q", carried.Display.Body, want)
			}
		}
		for _, unwanted := range []string{source.Summary, source.Findings[0].Body, source.Findings[1].Body} {
			if strings.Contains(carried.Display.Body, unwanted) {
				t.Errorf("carried comment = %q, repeats %q", carried.Display.Body, unwanted)
			}
		}
		if carried.Display.URL == "" {
			t.Fatal("carried review has no comment URL")
		}
		return carried.Display
	}

	first := rebase("first base change\n")
	second := rebase("second base change\n")
	if strings.Contains(second.Body, first.URL) || strings.Count(second.Body, "Carried over") != 1 {
		t.Errorf("second carried comment = %q, want one carry notice and no link to %s", second.Body, first.URL)
	}
}

func TestCarryReviewLinksToSourceKindAndPlan(t *testing.T) {
	f := newFixture(t)
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	source := issue.Review{Head: "original", Verdict: ledger.OutcomeApprove, Risky: true, PlanStarted: started}
	f.seedReview(source)
	f.seedReview(issue.Review{Head: source.Head, Verdict: ledger.OutcomeApprove, Risky: true, PlanStarted: started.Add(time.Hour)})
	f.seedReview(issue.Review{Head: source.Head, Verdict: ledger.OutcomeApprove, PlanStarted: started})
	original := f.document().PullRequests[70].Reviews[0].Display.URL
	if original == "" {
		t.Fatal("seeded review has no comment URL")
	}

	rec := decidetest.ReviewRow(config.RoleRechecker, ledger.OutcomeHolds, "rebased", decidetest.WithStarted(time.Now()))
	if err := f.s.delivery.Apply(context.Background(), 7, nil, carried{pr: 70, source: source, head: "rebased", note: "Rebased without conflicts.", rec: rec}); err != nil {
		t.Fatal(err)
	}

	reviews := f.document().PullRequests[70].Reviews
	want := "[review of original](" + original + ")"
	if body := reviews[len(reviews)-1].Display.Body; !strings.Contains(body, want) {
		t.Errorf("carried comment = %q, missing %q", body, want)
	}
}

// carried stores a carried review as the rechecker's update does.
//
// Deliberate duplication: carried in jobs/recheck stores the same. Join them if
// these tests can run the rechecker instead.
type carried struct {
	pr     int
	source issue.Review
	head   string
	note   string
	rec    ledger.Attempt
}

func (r carried) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	d.CarryReview(issue.PushReview{PR: r.pr, Source: r.source, Note: r.note}, r.head, issue.KeyMarker(issue.KindReview, ledger.TimeKey(r.rec.Started)))
	return nil
}
