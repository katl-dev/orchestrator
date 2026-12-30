package ledger

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/roles"
)

// A nit edit is an optional cosmetic pass on an approved head. Rejects
// spending the author's allowance on it, replacing the author's account or
// follow-ups with its own, and judging its head's risk again.
func TestNitEditIsNotTheAuthorsAttempt(t *testing.T) {
	decisions := []roles.DecisionGroup{{Decision: "Use the new lease kind"}}
	author := implemented("h1", 1)
	author.Started, author.Decisions = time.Unix(1, 0), decisions
	edit := doneRow(config.RoleImplementer, withFrom("h1"), withHead("h2"), withStarted(time.Unix(2, 0)))
	edit.Nit, edit.Decisions = true, []roles.DecisionGroup{}
	before := Ledger{Attempts: []Attempt{author, verdict(OutcomeOrdinary, "h1")}}
	after := Ledger{Attempts: append(before.Attempts, edit)}

	if got, want := after.SpentAttempts(config.RoleImplementer), before.SpentAttempts(config.RoleImplementer); got != want {
		t.Errorf("spent %d attempts, want %d", got, want)
	}
	if got := after.FollowUpAttempts(); len(got) != 1 || !got[0].Started.Equal(author.Started) {
		t.Errorf("follow-up attempts = %+v, want the author's", got)
	}
	if got := after.AuthorDecisions("h2"); len(got) != 1 || got[0].Decision != decisions[0].Decision {
		t.Errorf("account = %+v, want the author's", got)
	}
	if mark, unjudged := after.JudgedRisk("h2", time.Time{}); mark != nil || unjudged {
		t.Errorf("mark %+v, unjudged %t, want the ordinary verdict to hold", mark, unjudged)
	}
}
