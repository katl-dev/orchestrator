package decide

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// An epic closes only over a complete list of distinct closed sub-issues.
// Issue numbers are scoped to their repositories, so two children with one
// number are still two members.
func TestParentRequiresCompleteNonemptyMembership(t *testing.T) {
	external := githubtest.SubIssue(8, "closed", "not_planned")
	external.ID = 8000
	external.RepositoryURL = "https://api.github.com/repos/other/repo"
	for _, tc := range []struct {
		name  string
		total int
		subs  []github.Issue
		want  ActionKind
	}{
		{"empty", 0, nil, ActWait},
		{"missing", 2, []github.Issue{githubtest.SubIssue(8, "closed", "completed")}, ActWait},
		{"duplicate", 2, []github.Issue{githubtest.SubIssue(8, "closed", ""), githubtest.SubIssue(8, "closed", "")}, ActWait},
		{"unknown state", 1, []github.Issue{githubtest.SubIssue(8, "", "")}, ActWait},
		{"open", 1, []github.Issue{githubtest.SubIssue(8, "open", "")}, ActWait},
		{"same number in two repositories", 2, []github.Issue{githubtest.SubIssue(8, "closed", "completed"), external}, ActCloseParent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := decidetest.OpenIssue()
			parent.SubIssues.Total = tc.total
			o := Facts{Snapshot: issue.Snapshot{Issue: parent}, SubIssues: tc.subs}
			if got := Parent(o); got.Kind != tc.want {
				t.Errorf("parent = %s (%s), want %s", got.Kind, got.Reason, tc.want)
			}
		})
	}
}

// Triage of a claim that could not be checked needs what was wrong with it and
// what was claimed.
func TestUncheckedMetGoesToTriage(t *testing.T) {
	const reason, account = "could not verify commit", "The code covers the criterion."
	rec := decidetest.EndedRow(config.RolePlanner, ledger.OutcomeMetUnchecked)
	rec.Met = &ledger.MetEvidence{Account: account, Unchecked: reason}
	o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{rec}}}}
	act := derive(o, decidetest.TriageLimits)
	if act.Kind != ActTriage || !strings.Contains(act.Reason, reason) || !strings.Contains(act.Reason, account) {
		t.Errorf("next = %s (%s), want triage with evidence", act.Kind, act.Reason)
	}
}
