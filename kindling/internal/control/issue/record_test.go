package issue

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Check rounds are not turns: a reload launches the agent again without a round,
// and a role without a check loop has turns but no rounds.
func TestLedgerCountsTurns(t *testing.T) {
	body := RenderLedger(ledger.Ledger{Attempts: []ledger.Attempt{
		{Role: config.RoleImplementer, Outcome: ledger.OutcomeDone, Profile: "one/a/low", Rounds: 2, Turns: make([]ledger.ExecutionEvidence, 3)},
		{Role: config.RoleScout, Outcome: ledger.OutcomeFailed, Profile: "one/b/low", Turns: make([]ledger.ExecutionEvidence, 2)},
		{Role: config.RoleImplementer, Outcome: ledger.OutcomeDone, Profile: "one/c/low", Rounds: 1},
	}})
	for _, row := range []string{
		"| implementer | `one/a/low` | done |  | 3 |",
		"| scout | `one/b/low` | failed |  | 2 |",
		"| implementer | `one/c/low` | done |  |  |",
	} {
		if !strings.Contains(body, row) {
			t.Errorf("ledger has no row %q:\n%s", row, body)
		}
	}
}

func TestRenderReviewFamily(t *testing.T) {
	const header = "**Kindling review** of h by `one/a/low`: **approve**\n\nThe change is sound.\n"
	for _, tc := range []struct{ family, author, paragraph string }{
		{"same", "two/c/low", "\n**Same model family.** This judgment comes from the model family of `two/c/low`, which wrote the head, because kindling's configuration lists no profile of another family for this role that can run.\n"},
		{"unknown", "gone/e/low", "\n**Model family unknown.** The model family of `gone/e/low`, which wrote the head, is not in kindling's configuration, so this judgment may come from the same family.\n"},
		{},
	} {
		t.Run(tc.family, func(t *testing.T) {
			review := Review{
				Head:    "h",
				Profile: "one/a/low",
				Verdict: ledger.OutcomeApprove,
				Summary: "The change is sound.",
				Family:  tc.family,
				Author:  tc.author,
			}
			if got, want := RenderReview(review), header+tc.paragraph; got != want {
				t.Errorf("rendered review = %q, want %q", got, want)
			}
		})
	}
}

func TestNeutralise(t *testing.T) {
	tests := []struct{ in, want string }{
		{"thanks @octocat", "thanks @\u200boctocat"},
		{"Fixes #12 and closes owner/repo#3", "Fixes \u200b#12 and closes \u200bowner/repo#\u200b3"},
		{"resolved: #4", "resolved: \u200b#4"},
		{"<!-- kindling:ledger abc -->", "&lt;!-- kindling:ledger abc -->"},
		{"an email a@b.c is kept apart from mentions", "an email a@\u200bb.c is kept apart from mentions"},
		{"prefixes #5 untouched", "prefixes #5 untouched"},
	}
	for _, tt := range tests {
		if got := Neutralise(tt.in); got != tt.want {
			t.Errorf("neutralise(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
