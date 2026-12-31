package github

import (
	"testing"

	"github.com/katl-dev/orchestrator/review"
)

// A verdict must map to the correct conclusion and keep its own title and
// review link. Queued and neutral states must also carry a class.
func TestReviewCheckConstructors(t *testing.T) {
	const prefix, head = "my-tool", "abc123"
	for _, class := range []struct {
		name  string
		risky bool
	}{{"ordinary", false}, {"risky", true}} {
		t.Run(class.name, func(t *testing.T) {
			assertCheck := func(t *testing.T, got Check, state CheckState) {
				t.Helper()
				state.Title += " (" + class.name + ")"
				want := Check{Head: head, Name: "my-tool/review", Key: "abc123/my-tool/review", CheckState: state}
				if got != want {
					t.Fatalf("check = %+v, want %+v", got, want)
				}
			}
			for _, tc := range []struct {
				verdict    review.Verdict
				conclusion string
				title      string
			}{
				{review.Approve, "success", "Review verdict: approve"},
				{review.Changes, "failure", "Review verdict: changes"},
				{review.Design, "failure", "Review verdict: design"},
			} {
				t.Run(string(tc.verdict), func(t *testing.T) {
					got, err := ConcludedReviewCheck(prefix, head, class.risky, tc.verdict, reviewURL)
					if err != nil {
						t.Fatal(err)
					}
					assertCheck(t, got, CheckState{
						Status:     "completed",
						Conclusion: tc.conclusion,
						Title:      tc.title,
						Summary:    "[Review in force](" + reviewURL + ")",
					})
				})
			}
			assertCheck(t, QueuedReviewCheck(prefix, head, class.risky), CheckState{
				Status:  "queued",
				Title:   "Review queued",
				Summary: "The head has been classified.",
			})
			assertCheck(t, NoReviewNeededCheck(prefix, head, class.risky), CheckState{
				Status:     "completed",
				Conclusion: "neutral",
				Title:      "No review needed",
				Summary:    "This head does not require a review.",
			})
		})
	}
	for _, tc := range []struct {
		name    string
		verdict review.Verdict
		url     string
	}{
		{"unknown verdict", "unknown", reviewURL},
		{"empty URL", review.Approve, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := ConcludedReviewCheck(prefix, head, false, tc.verdict, tc.url); err == nil || got != (Check{}) {
				t.Fatalf("invalid concluded check = (%+v, %v), want zero value and error", got, err)
			}
		})
	}
}
