package issue

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func TestRenderReviewCarry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		carried *CarriedReview
		want    string
	}{
		{
			name: "full review",
			want: "**Kindling risky-change review** of 0123456789ab by `two/d/low`: **approve**\n\n" +
				"The review summary.\n\n- **nit** `file.txt:1`: A small finding.",
		},
		{
			name:    "unpublished original",
			carried: &CarriedReview{From: "previous", Origin: "original", Note: "Rebased."},
			want: "**Kindling risky-change review** of 0123456789ab by `two/d/low`: **approve**\n\n" +
				"Carried over from previous: Rebased.\n\nThe review of original above still holds.\n",
		},
		{
			name:    "recheck note with a mention and a comment marker",
			carried: &CarriedReview{From: "previous", Origin: "original", URL: "https://gh.test/c/1", Note: "@user kept the change. <!-- marker -->"},
			want: "**Kindling risky-change review** of 0123456789ab by `two/d/low`: **approve**\n\n" +
				"Carried over from previous: @\u200buser kept the change. &lt;!-- marker -->\n\n" +
				"The [review of original](https://gh.test/c/1) still holds.\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			review := Review{
				Head:    "0123456789abcdef",
				Profile: "two/d/low",
				Verdict: ledger.OutcomeApprove,
				Summary: "The review summary.",
				Findings: []Finding{
					{Path: "file.txt", Line: 1, Severity: SeverityNit, Body: "A small finding."},
				},
				Risky:   true,
				Carried: tc.carried,
			}
			if got := RenderReview(review); got != tc.want {
				t.Errorf("renderReview = %q, want %q", got, tc.want)
			}
		})
	}
}
