package control

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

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
		f.repo.commit("main", map[string]string{"base.txt": baseContent}, "move base")
		o, err := f.s.observe(ctx, 7)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.s.rebaseJob(ctx, o, action{}); err != nil {
			t.Fatal(err)
		}
		head := f.repo.run(f.repo.origin, "rev-parse", "refs/heads/"+branchName(7))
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

	if err := f.s.carryReview(context.Background(), 7, 70, source, "rebased", "Rebased without conflicts."); err != nil {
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
