package decide

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func TestDeriveReleasedPrerequisite(t *testing.T) {
	limits := decidetest.TriageLimits
	released := func(role string, need *ledger.Need) ledger.Ledger {
		return ledger.Ledger{Attempts: decidetest.StoppedBy(role, need)}
	}
	replan := new(decidetest.AttemptRow("", func(a *ledger.Attempt) { a.Triage = &ledger.Triage{Action: ledger.TriageChange} }))
	other := &ledger.Need{Kind: ledger.NeedDesign, Summary: "Blocked by #30: x"}

	for _, tc := range []struct {
		name string
		o    Facts
		want ActionKind
	}{
		{"link before planning", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), NamedOpen: []int{30}, Ledger: released(config.RolePlanner, decidetest.BlockedNeed)}}, ActUnblock},
		{"inside a replan", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Replan: replan, NamedOpen: []int{30}, Ledger: released(config.RolePlanner, decidetest.BlockedNeed)}}, ActUnblock},
		{"a blocker GitHub records", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), NamedOpen: []int{30}, Ledger: released(config.RolePlanner, decidetest.BlockedNeed)}, BlockedBy: []int{30}}, ActWait},
		{"one link already recorded", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), NamedOpen: []int{30, 31}, Ledger: released(config.RolePlanner, decidetest.BlockedNeed)}, BlockedBy: []int{30}}, ActUnblock},
		{"every named issue closed", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: released(config.RolePlanner, decidetest.BlockedNeed)}}, ActPlan},
		{"another kind of stop", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: released(config.RolePlanner, other)}}, ActPlan},
	} {
		got := derive(tc.o, limits)
		if got.Kind != tc.want {
			t.Errorf("%s: %v (%s), want %v", tc.name, got.Kind, got.Reason, tc.want)
		}
	}
}

// Reject treating the release as the end of the link, or waiting after
// the prerequisite has closed.
func TestDeriveReleasedLinkedPrerequisite(t *testing.T) {
	need := decidetest.PrerequisiteNeed(30)
	linked := []ledger.Attempt{
		decidetest.StoppedRow(config.RoleImplementer, need, decidetest.WithDetail("")),
		{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{30}},
	}
	hold := []ledger.Attempt{
		decidetest.KindlingRow(ledger.OutcomeEscalated),
		decidetest.KindlingRow(ledger.OutcomeReleased),
	}
	operatorStop := decidetest.OperatorStoppedRow(config.RoleImplementer)
	pr := githubtest.OpenPR("h1", false)
	for _, tc := range []struct {
		name     string
		pr       *github.PR
		after    []ledger.Attempt
		blockers []int
		want     ActionKind
	}{
		{"open blocker after release", pr, hold, []int{30}, ActWait},
		{"open blocker after two releases and an operator stop", pr, slices.Concat(hold, []ledger.Attempt{operatorStop}, hold), []int{30}, ActWait},
		{"closed blocker after release", pr, hold, nil, ActMerge},
		{"closed blocker without a hold", pr, nil, nil, ActMerge},
		{"open blocker without a pull request", nil, hold, []int{30}, ActWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     tc.pr,
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
					Ledger: ledger.Ledger{Attempts: slices.Concat(linked, tc.after)},
				},
				BlockedBy: tc.blockers,
			}
			got := derive(o, decidetest.TriageLimits)
			if got.Kind != tc.want {
				t.Fatalf("next = %v (%s), want %v", got.Kind, got.Reason, tc.want)
			}
			if tc.want == ActWait && !strings.Contains(got.Reason, "blocked by #30") {
				t.Errorf("wait reason = %q, want blocker #30", got.Reason)
			}
		})
	}
}
