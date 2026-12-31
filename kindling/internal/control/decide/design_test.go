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

// designPR is a design issue's open PR head h1, with the given CI state and
// ledger, and an approving review.
func designPR(ci issue.CIState, history ...ledger.Attempt) Facts {
	return Facts{
		Snapshot: issue.Snapshot{
			Author:   config.RoleDesigner,
			Issue:    decidetest.OpenIssue(),
			PR:       githubtest.OpenPR("h1", false),
			CI:       ci,
			Review:   &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
			Ledger:   ledger.Ledger{Attempts: history},
			CIFailed: []github.Job{{Name: "docs", Conclusion: "failure"}},
		},
	}
}

// A ledger that counts designer attempts as the implementer's, or not at all,
// leaves a design issue unlimited; counting only entries named designer
// strands the issues whose designer attempts were recorded as implementer's.
func TestDesignerAttemptsAreLimited(t *testing.T) {
	limits := config.Limits{Attempts: 3}
	for name, role := range map[string]string{"designer": config.RoleDesigner, "legacy implementer": config.RoleImplementer} {
		t.Run(name, func(t *testing.T) {
			a := decidetest.EndedRow(role, ledger.OutcomeChecksFailed)
			o := Facts{Snapshot: issue.Snapshot{Author: config.RoleDesigner, Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{a, a, a}}}}
			act := derive(o, limits)
			if act.Kind != ActTriage || !decidetest.TriageOf(act.Job).Final || !strings.Contains(act.Reason, "3 designer attempts") {
				t.Errorf("after 3 attempts: %v %q, want final triage naming designer attempts", act.Kind, act.Reason)
			}
			o.Ledger.Attempts = o.Ledger.Attempts[:2]
			if act := derive(o, limits); act.Kind != ActImplement {
				t.Errorf("after 2 attempts: %v, want another attempt", act.Kind)
			}
		})
	}

	// The implementer's attempts on an ordinary issue are not the designer's.
	o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Designed(ledger.OutcomeChecksFailed, ""), decidetest.Designed(ledger.OutcomeChecksFailed, ""), decidetest.Designed(ledger.OutcomeChecksFailed, "")}}}}
	if act := derive(o, limits); act.Kind != ActImplement {
		t.Errorf("designer entries limited an ordinary issue: %v", act.Kind)
	}
}

// Exhausted design review must go directly to Action needed, including when
// CI has also failed. The latest rejection's decision is the designer's to settle.
func TestDesignReviewExhaustion(t *testing.T) {
	for _, tc := range []struct {
		name             string
		attempts, rounds int
		ci               issue.CIState
	}{
		{name: "rounds", attempts: 3, rounds: 1, ci: issue.CISuccess},
		{name: "rounds with failing CI", attempts: 3, rounds: 1, ci: issue.CIFailure},
		{name: "designer attempts", attempts: 1, rounds: 3, ci: issue.CISuccess},
		{name: "designer attempts with failing CI", attempts: 1, rounds: 3, ci: issue.CIFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := designPR(tc.ci, decidetest.DesignDone("h1"), decidetest.ReviewRow(config.RoleDesignReviewer, ledger.OutcomeDesign, "h1"))
			o.Review.Verdict = ledger.OutcomeDesign
			limits := decidetest.TriageLimits
			limits.Attempts, limits.ReviewRounds = tc.attempts, tc.rounds
			act := derive(o, limits)
			if act.Kind != ActEscalate || act.Statement == nil || act.Statement.Cause != ledger.CauseDesignReview || !OwnsPath(act.Statement.Cause) {
				t.Fatalf("derive = %+v, want direct design-review hold", act)
			}
		})
	}
}

func TestDesignCIFailureOnBehindHeadRebases(t *testing.T) {
	for _, tt := range []struct {
		name     string
		attempts []ledger.Attempt
	}{
		{name: "before a fixer attempt"},
		{name: "after a failed fixer attempt", attempts: []ledger.Attempt{decidetest.Fixed(ledger.OutcomeChecksFailed, "h1", "")}},
		{
			name: "after a triage retry",
			attempts: []ledger.Attempt{
				decidetest.Fixed(ledger.OutcomeChecksFailed, "h1", ""),
				decidetest.TriageRow(ledger.Triage{Action: ledger.TriageRetry}),
				decidetest.KindlingRow(ledger.OutcomeDeferred),
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := designPR(issue.CIFailure, append([]ledger.Attempt{decidetest.DesignDone("h1")}, tt.attempts...)...)
			o.Behind = true
			if act := derive(o, decidetest.TriageLimits); act.Kind != ActRebase {
				t.Errorf("derive = %v (%s), want rebase", act.Kind, act.Reason)
			}
		})
	}
}

// Regression for the rule above being applied to every issue.
func TestOrdinaryChangeIsStillReviewed(t *testing.T) {
	o := designPR(issue.CISuccess, decidetest.Implemented("h1", 1))
	o.Author, o.Review = "", nil
	if act := derive(o, decidetest.Limits); act.Kind != ActReview {
		t.Errorf("green unreviewed ordinary PR: %v, want review", act.Kind)
	}
}

// Wrong implementation: resuming the designer for a failed CI run, as for an
// ordinary issue, or fixing without bound.
func TestDesignCIFailureGoesToTheFixer(t *testing.T) {
	o := designPR(issue.CIFailure, decidetest.DesignDone("h1"))
	act := derive(o, decidetest.Limits)
	if act.Kind != ActFix || decidetest.FixOf(act.Job) == nil || decidetest.FixOf(act.Job).Head != "h1" || len(decidetest.FixOf(act.Job).CI) != 1 {
		t.Fatalf("CI failure on a design PR: %+v, want the fixer on h1 with the failing job", act)
	}

	// The fixer's pushed fix is a rebase-like rewrite: the designer still
	// authored the head, and a second failure is fixed once more.
	o = designPR(issue.CIFailure, decidetest.DesignDone("h1"), decidetest.FixDone("h1", "h2"))
	o.PR = githubtest.OpenPR("h2", false)
	if act := derive(o, decidetest.Limits); act.Kind != ActFix {
		t.Errorf("CI failing on the fixer's head: %v, want another fixer attempt", act.Kind)
	}

	// A fixer that left the head failing the checks sends it to final triage.
	o = designPR(issue.CIFailure, decidetest.DesignDone("h1"), decidetest.Fixed(ledger.OutcomeChecksFailed, "h1", ""))
	if act := derive(o, decidetest.Limits); act.Kind != ActTriage || !decidetest.TriageOf(act.Job).Final {
		t.Errorf("after the fixer failed: %v, want final triage", act.Kind)
	}

	// The loop is bounded by the attempt limit.
	o = designPR(issue.CIFailure, decidetest.DesignDone("h1"),
		decidetest.FixDone("h1", "h2"), decidetest.FixDone("h2", "h3"), decidetest.FixDone("h3", "h4"))
	o.PR = githubtest.OpenPR("h4", false)
	if act := derive(o, decidetest.Limits); act.Kind != ActTriage || !decidetest.TriageOf(act.Job).Final {
		t.Errorf("after %d fixer attempts: %v, want final triage", decidetest.Limits.Attempts, act.Kind)
	}

	// The maintainer's request for changes still goes to the designer.
	o = designPR(issue.CISuccess, decidetest.DesignDone("h1"))
	o.Asked = true
	if act := derive(o, decidetest.Limits); act.Kind != ActImplement {
		t.Errorf("maintainer asked for changes: %v, want the designer", act.Kind)
	}
}
