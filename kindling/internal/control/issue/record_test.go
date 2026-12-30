package issue

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// Legacy rebases must recover the writer through their source heads. A
// recorded profile remains authoritative even when the source differs.
func TestWriterReadsOlderCleanRebaseRecords(t *testing.T) {
	l := Ledger{Attempts: []Attempt{
		doneRow(config.RoleImplementer, withHead("h1"), withProfile("two/c/low")),
		rebasedRow("h1", "h2"),
		rebasedRow("h2", "h3"),
	}}
	if got := l.Writer("h3"); got == nil || *got != "two/c/low" {
		t.Errorf("writer of legacy rebase = %v, want two/c/low", got)
	}

	for _, outcome := range []string{OutcomeRebased, OutcomePushing} {
		l.Attempts[2].Outcome = outcome
		l.Attempts[2].Profile = "one/b/low"
		if got := l.Writer("h3"); got == nil || *got != "one/b/low" {
			t.Errorf("writer of %s rebase = %v, want one/b/low", outcome, got)
		}
	}
}

// Changing review roles must not reset the plan's shared round allowance.
func TestRejectionsCountBothReviewers(t *testing.T) {
	l := Ledger{Attempts: []Attempt{
		{Role: config.RoleReviewer, PlanStarted: planStarted, Outcome: OutcomeChanges},
		doneRow(config.RoleImplementer, withHead("h2"), func(a *Attempt) { a.PlanStarted = planStarted }),
		{Role: config.RoleRiskyReviewer, PlanStarted: planStarted, Outcome: OutcomeChanges},
		implemented("h3", 1),
		reviewRow(config.RoleRiskyReviewer, OutcomeChanges, ""),
	}}
	if count, latest := l.Rejections(planStarted, config.RoleImplementer); count != 2 || latest != OutcomeChanges {
		t.Errorf("rejections in this plan = %d, latest %q, want two changes verdicts", count, latest)
	}
}

// Treating a resolver or fixer as the author would count three rounds.
func TestRejectionsAfterRewrite(t *testing.T) {
	for _, tt := range []struct {
		name     string
		response Attempt
	}{
		{"author writes a head", implemented("h4", 1)},
		{"author answers on the same head", doneRow(config.RoleImplementer, withHead("h3"), func(a *Attempt) { a.Unchanged = true })},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := rewrittenRejectionLedger()
			l.Attempts = append(l.Attempts, tt.response, reviewRow(config.RoleReviewer, OutcomeChanges, tt.response.Head))
			if count, latest := l.Rejections(time.Time{}, config.RoleImplementer); count != 2 || latest != OutcomeChanges {
				t.Errorf("rejections = %d, latest %q, want 2 and %q", count, latest, OutcomeChanges)
			}
		})
	}
}

// Skipping an uncounted rejection entirely would hide its design verdict.
func TestRejectionsKeepLatestUncountedDesignVerdict(t *testing.T) {
	l := rewrittenRejectionLedger()
	l.Attempts[len(l.Attempts)-1].Outcome = OutcomeDesign
	if count, latest := l.Rejections(time.Time{}, config.RoleImplementer); count != 1 || latest != OutcomeDesign {
		t.Errorf("rejections = %d, latest %q, want 1 and %q", count, latest, OutcomeDesign)
	}
}

// Check rounds are not turns: a reload launches the agent again without a round,
// and a role without a check loop has turns but no rounds.
func TestLedgerCountsTurns(t *testing.T) {
	body := RenderLedger(Ledger{Attempts: []Attempt{
		doneRow(config.RoleImplementer, withProfile("one/a/low"), func(a *Attempt) {
			a.Rounds = 2
			a.Turns = make([]ExecutionEvidence, 3)
		}),
		failedRow(config.RoleScout, "", withProfile("one/b/low"), func(a *Attempt) { a.Turns = make([]ExecutionEvidence, 2) }),
		doneRow(config.RoleImplementer, withProfile("one/c/low"), func(a *Attempt) { a.Rounds = 1 }),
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
				Head: "h", Profile: "one/a/low", Verdict: OutcomeApprove, Summary: "The change is sound.",
				Family: tc.family, Author: tc.author,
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

func TestLegacyBlockedAttemptReadsAsPrerequisite(t *testing.T) {
	var a Attempt
	if err := json.Unmarshal([]byte("{\"outcome\":\"blocked\",\"detail\":\"q\"}"), &a); err != nil {
		t.Fatal(err)
	}
	if a.Outcome != OutcomeStopped || a.Need == nil || a.Need.Kind != NeedPrerequisite || a.Need.What != "q" {
		t.Errorf("attempt = %+v, need = %+v", a, a.Need)
	}
}
