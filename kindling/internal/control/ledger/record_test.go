package ledger

import (
	"encoding/json"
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

func TestLegacyBlockedAttemptReadsAsPrerequisite(t *testing.T) {
	var a Attempt
	if err := json.Unmarshal([]byte("{\"outcome\":\"blocked\",\"detail\":\"q\"}"), &a); err != nil {
		t.Fatal(err)
	}
	if a.Outcome != OutcomeStopped || a.Need == nil || a.Need.Kind != NeedPrerequisite || a.Need.What != "q" {
		t.Errorf("attempt = %+v, need = %+v", a, a.Need)
	}
}
