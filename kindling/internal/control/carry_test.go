package control

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/gitws/gitwstest"
)

// Reject carrying the review only after the original rebase job pushes.
func TestCancelledCleanRebasePushCarriesReview(t *testing.T) {
	f := newSerialFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Slots = 1
	h := &scriptedReviewer{}
	f.fakeDelivery(h)
	from := f.approvedPR(write(t, "file.txt"))
	f.clearReviews()
	source := Review{Head: from, Profile: "two/d/low", Verdict: outcomeApprove, Summary: "The queue change preserves work."}
	f.seedReview(source)
	f.repo.Commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
	f.edit(func(st *ghState) { st.Behind, st.TrackPR = 1, true })

	o, err := f.s.observe(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if o.review == nil || o.review.Head != from || o.rereview {
		t.Fatalf("rebase setup did not select the review of %s: %+v", from, o.review)
	}
	marker, log := f.stallPush(false)
	gitwstest.CancelAt(t, marker, nil, func(ctx context.Context) error {
		return runRebase(f.s, ctx, jobOf(o), o, action{})
	})
	doc := f.document()
	head, pending := doc.pendingHead()
	if !pending || doc.Push.Carry == nil || head == from || f.issueBranchHead() != from {
		t.Fatalf("interrupted rebase did not stage a review and a new head: push = %+v, head = %q", doc.Push, head)
	}

	t.Setenv("KINDLING_TEST_PUSH_STALL", "")
	f.reopenStore()
	f.must()
	if got := f.issueBranchHead(); got != head || f.document().Push != nil {
		t.Fatalf("recovered branch = %q, want settled rebase at %s", got, head)
	}
	f.edit(func(st *ghState) { st.Behind, st.CIStatus = 0, "in_progress" })
	f.must()
	f.s.jobs.Wait()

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
	source := Review{
		Head:    from,
		Profile: "one/a/low",
		Verdict: outcomeApprove,
		Summary: "The change preserves the issue graph.",
		Findings: []Finding{
			{Path: "file.txt", Line: 1, Severity: severityNit, Body: "Use a more specific example."},
			followUpAt("file.txt", 2, tableDraft()),
		},
	}
	f.seedReview(source)
	original := f.document().PullRequests[70].Reviews[0].Display.URL
	if original == "" {
		t.Fatal("seeded review has no comment URL")
	}

	ctx := context.Background()
	rebase := func(baseContent string) display {
		t.Helper()
		f.repo.Commit("main", map[string]string{"base.txt": baseContent}, "move base")
		o, err := f.s.observe(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		if err := runRebase(f.s, ctx, jobOf(o), o, action{}); err != nil {
			t.Fatal(err)
		}
		head := f.repo.Run(f.repo.Origin, "rev-parse", "refs/heads/"+branchName(7))
		if head == o.pr.Head.SHA {
			t.Fatal("rebase did not move the remote head")
		}
		f.edit(func(st *ghState) { st.PR.Head.SHA = head })

		reviews := f.document().PullRequests[70].Reviews
		carried := reviews[len(reviews)-1]
		if carried.Value.Head != head || carried.Value.Verdict != source.Verdict || carried.Value.Summary != source.Summary ||
			!reflect.DeepEqual(carried.Value.Findings, source.Findings) {
			t.Fatalf("carried review = %+v, want review %+v at %s", carried.Value, source, head)
		}
		header := fmt.Sprintf("**Kindling review** of %s by `one/a/low`: **approve**\n", head[:12])
		link := fmt.Sprintf("[review of %s](%s)", from[:12], original)
		for _, want := range []string{header, "Carried over from " + o.pr.Head.SHA[:12], link} {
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
	source := Review{Head: "original", Verdict: outcomeApprove, Risky: true, PlanStarted: started}
	f.seedReview(source)
	f.seedReview(Review{Head: source.Head, Verdict: outcomeApprove, Risky: true, PlanStarted: started.Add(time.Hour)})
	f.seedReview(Review{Head: source.Head, Verdict: outcomeApprove, PlanStarted: started})
	original := f.document().PullRequests[70].Reviews[0].Display.URL
	if original == "" {
		t.Fatal("seeded review has no comment URL")
	}

	rec := reviewRow(config.RoleRechecker, outcomeHolds, "rebased", withStarted(time.Now()))
	if err := f.s.storeUpdate(context.Background(), &job{issue: 7}, recordedCarry{pr: 70, source: source, head: "rebased", note: "Rebased without conflicts.", rec: rec}); err != nil {
		t.Fatal(err)
	}

	reviews := f.document().PullRequests[70].Reviews
	want := "[review of original](" + original + ")"
	if body := reviews[len(reviews)-1].Display.Body; !strings.Contains(body, want) {
		t.Errorf("carried comment = %q, missing %q", body, want)
	}
}

func TestRenderReviewCarry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		carried *carriedReview
		want    string
	}{
		{
			name: "full review",
			want: "**Kindling risky-change review** of 0123456789ab by `two/d/low`: **approve**\n\n" +
				"The review summary.\n\n- **nit** `file.txt:1`: A small finding.",
		},
		{
			name:    "unpublished original",
			carried: &carriedReview{From: "previous", Origin: "original", Note: "Rebased."},
			want: "**Kindling risky-change review** of 0123456789ab by `two/d/low`: **approve**\n\n" +
				"Carried over from previous: Rebased.\n\nThe review of original above still holds.\n",
		},
		{
			name:    "recheck note with a mention and a comment marker",
			carried: &carriedReview{From: "previous", Origin: "original", URL: "https://gh.test/c/1", Note: "@user kept the change. <!-- marker -->"},
			want: "**Kindling risky-change review** of 0123456789ab by `two/d/low`: **approve**\n\n" +
				"Carried over from previous: @\u200buser kept the change. &lt;!-- marker -->\n\n" +
				"The [review of original](https://gh.test/c/1) still holds.\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			review := Review{
				Head:    "0123456789abcdef",
				Profile: "two/d/low",
				Verdict: outcomeApprove,
				Summary: "The review summary.",
				Findings: []Finding{
					{Path: "file.txt", Line: 1, Severity: severityNit, Body: "A small finding."},
				},
				Risky:   true,
				Carried: tc.carried,
			}
			if got := renderReview(review); got != tc.want {
				t.Errorf("renderReview = %q, want %q", got, tc.want)
			}
		})
	}
}
