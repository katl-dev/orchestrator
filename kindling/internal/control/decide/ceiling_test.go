package decide

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Direct holds take precedence over the queue wait. Escalations that would
// lead to ceiling diagnosis wait for the queue to dispose of the entry first.
func TestCeilingActionOwnsPath(t *testing.T) {
	o := Facts{
		Snapshot: issue.Snapshot{
			Issue: decidetest.OpenIssue(),
			PR:    githubtest.OpenPR("h1", false),
		},
		MergeQueue: github.MergeQueueState{Queued: true},
	}
	o.Spend.Outcome = issues.AtCeiling
	for _, cause := range []string{ledger.CauseNeed, ledger.CauseParent, ledger.CauseUnassignedDrafts, ledger.CauseSpend, ledger.CauseCeiling, ledger.CauseHarness} {
		act := Action{Kind: ActEscalate, Reason: "original stop", Statement: &ledger.Statement{Cause: cause}}
		if got := ceilingAction(o, act, decidetest.SpendLimits()); got != act {
			t.Errorf("ceilingAction for %q = %+v, want unchanged escalation", cause, got)
		}
	}
	for _, cause := range []string{ledger.CauseRefused, ledger.CauseDelivery} {
		act := Action{Kind: ActEscalate, Reason: "original stop", Statement: &ledger.Statement{Cause: cause}}
		if got := ceilingAction(o, act, decidetest.SpendLimits()); got.Kind != ActWait || got.WaitStage != "Queued" {
			t.Errorf("ceilingAction for %q = %+v, want a queue wait", cause, got)
		}
	}
	o.MergeQueue.Queued = false
	act := Action{Kind: ActEscalate, Reason: "original stop", Statement: &ledger.Statement{Cause: ledger.CauseBudget}}
	if got := ceilingAction(o, act, decidetest.SpendLimits()); got.Kind != ActDiagnose {
		t.Errorf("ceilingAction for %q = %+v, want diagnosis", ledger.CauseBudget, got)
	}
}

// Reject claiming an unverified fix is installed, annotating another hold
// cause, or changing the supplied maintainer need in place.
func TestCeilingActionMaintainerNeed(t *testing.T) {
	history := ledger.Ledger{Attempts: []ledger.Attempt{{
		Role:             ledger.RoleKindling,
		Outcome:          ledger.OutcomeDeferred,
		Blockers:         []int{41},
		CeilingDiagnosis: &ledger.CeilingDiagnosis{Role: config.RoleImplementer},
	}}}
	for _, tc := range []struct {
		name     string
		cause    string
		observed Facts
		annotate bool
	}{
		{name: "verified", cause: ledger.CauseNeed, annotate: true},
		{name: "verification failed", cause: ledger.CauseNeed, observed: Facts{RecoveryProblem: ErrRecoveryInstallation}},
		{name: "waiting for build", cause: ledger.CauseNeed, observed: Facts{NeedsBuild: &RebuildNeed{Blocker: 41}}},
		{name: "blocker open", cause: ledger.CauseNeed, observed: Facts{BlockedBy: []int{41}}},
		{name: "parent hold", cause: ledger.CauseParent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.observed
			o.Issue, o.Ledger = decidetest.OpenIssue(), history
			original := ledger.Statement{
				Summary:  "Grant access",
				Blocks:   "The migration record is restricted.",
				Why:      "The maintainer owns the record.",
				Do:       "Grant read access to the record.",
				Category: "access",
				Cause:    tc.cause,
				Raised:   time.Unix(1, 0),
				URL:      "https://example.com/hold",
			}
			input, want := original, original
			act := Action{Kind: ActEscalate, Reason: "original stop", Statement: &input}
			wantAct := act
			wantAct.Statement = &want
			if tc.annotate {
				want.Blocks += "\n\nThe running build contains the diagnosed fix from #41."
			}
			got := ceilingAction(o, act, decidetest.SpendLimits())
			if !reflect.DeepEqual(got, wantAct) {
				t.Errorf("action = %+v with statement %+v, want %+v with statement %+v", got, got.Statement, wantAct, want)
			}
			if input != original {
				t.Errorf("input statement changed to %+v, want %+v", input, original)
			}
		})
	}
}

// Grouping requires a new model grant and must still stop at the outer cap.
func TestCeilingSplitGroupingHonorsSpendCap(t *testing.T) {
	o := Facts{
		Snapshot: issue.Snapshot{
			Issue:     decidetest.OpenIssue(),
			EpicSplit: &issue.EpicSplit{},
			Spend:     issue.Spend{Outcome: issues.AtCap},
		},
	}
	if next := derive(o, decidetest.SpendLimits()); next.Kind != ActEscalate || next.Statement == nil || next.Statement.Cause != ledger.CauseSpend {
		t.Fatalf("next = %s (%s), want a spend hold", next.Kind, next.Reason)
	}
}

// Rejects counting a rebase the resolver takes as an author grant, and a third
// author grant for a ceiling split's remainder.
func TestCeilingRemainderAuthorGrants(t *testing.T) {
	ghIssue := decidetest.OpenIssue()
	ghIssue.Body = issue.ReplacementBody(ghIssue, "The smaller scope.")
	started := decidetest.PlanStarted
	decision := ledger.Attempt{
		Started:      started,
		Triage:       &ledger.Triage{Action: ledger.TriageSplit, ReplacementBody: "The smaller scope."},
		TriageTarget: &ledger.TriageTarget{ReplacementScope: issue.ClosureScope(ghIssue)},
	}
	completion := decidetest.KindlingRow(ledger.OutcomeReplanned, decidetest.WithStarted(started.Add(time.Minute)))
	completion.Purpose = ledger.PurposeCeilingTriage
	completion.Replan = &ledger.ReplanCompletion{TriageStarted: started, SplitPart: 8}
	grant := decidetest.Implemented("h", 1)
	grant.Started = started.Add(time.Hour)
	o := Facts{
		Snapshot:      issue.Snapshot{Issue: ghIssue, Replan: &decision, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{completion, grant, grant}}},
		RemainderPart: github.Issue{Number: 8, State: "closed", StateReason: "completed"},
	}

	for _, act := range []Action{{Kind: ActImplement}, {Kind: ActFix}, {Kind: ActRebase, Escalated: true}} {
		got := ceilingAction(o, act, decidetest.Limits)
		if got.Kind != ActEscalate || !strings.Contains(got.Reason, "The two remainder author grants are spent.") {
			t.Errorf("ceilingAction for %s (escalated=%t) = %s with reason %q, want author grant hold", act.Kind, act.Escalated, got.Kind, got.Reason)
		}
	}
	act := Action{Kind: ActRebase, Reason: "behind the default branch"}
	if got := ceilingAction(o, act, decidetest.Limits); got != act {
		t.Errorf("ceilingAction for rebase without escalation = %+v, want unchanged action", got)
	}
}
