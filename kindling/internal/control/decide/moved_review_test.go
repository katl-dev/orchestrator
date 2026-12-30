package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func movedReviewHead(attempts ...ledger.Attempt) Facts {
	return lanePR(7, func(o *Facts) {
		o.Behind, o.Review = false, nil
		o.Ledger.Attempts = attempts
		o.Risk.Judged, o.RiskUnjudged = o.Ledger.JudgedRisk("h", o.PlanScope())
	})
}

// The hand-back is not a review. Rejects merging the unreviewed head, offering
// it to the risky-change reviewer again or judging it again.
func TestLowRiskHeadGoesToTheOrdinaryReviewer(t *testing.T) {
	o := movedReviewHead(
		decidetest.ReviewRow(config.RoleRiskJudge, ledger.OutcomeRisky, "h"),
		decidetest.ReviewRow(config.RoleRiskyReviewer, ledger.OutcomeLowRisk, "h"),
	)

	if act := derive(o, decidetest.Limits); act.Kind != ActReview || o.ReviewRole() != config.RoleReviewer {
		t.Errorf("%v (%s) by %s, want an ordinary review", act.Kind, act.Reason, o.ReviewRole())
	}
	o.Review = &issue.Review{Head: "h", Verdict: ledger.OutcomeApprove}
	if act := derive(o, decidetest.Limits); act.Kind != ActMerge {
		t.Errorf("approved: %v (%s), want a merge", act.Kind, act.Reason)
	}
}

// Rejects stopping the issue on one refused review.
func TestOneRefusedReviewLeadsToAnother(t *testing.T) {
	o := movedReviewHead(ledger.Attempt{Role: config.RoleReviewer, Outcome: ledger.OutcomeFailed, Refused: true, Head: "h"})
	o.RiskUnjudged = false

	if act := derive(o, decidetest.Limits); act.Kind != ActReview {
		t.Errorf("%v (%s), want a review", act.Kind, act.Reason)
	}
}

// A nit edit's carried approval settles the head. Rejects scouting it when the
// approved head needed no scout, and merging before the nits settle.
func TestMadeNitsMergeWithoutAnotherJudgment(t *testing.T) {
	o := lanePR(7, func(o *Facts) {
		o.Behind, o.AddedSince = false, 10
		o.Review.Nits.Status = issue.NitMade
	})

	if act := derive(o, decidetest.Limits); act.Kind != ActMerge {
		t.Errorf("made nits: %v (%s), want a merge", act.Kind, act.Reason)
	}
	o.Review.Nits.Status, o.AddedSince = issue.NitDropped, 0
	if act := derive(o, decidetest.Limits); act.Kind != ActMerge {
		t.Errorf("dropped nits: %v (%s), want a merge", act.Kind, act.Reason)
	}
}

// Rejects using the ordinary conflict or CI-fix route for a failed nit head,
// and waiting for a slot the restore never uses.
func TestFailedNitHeadIsRestored(t *testing.T) {
	for _, role := range []string{config.RoleImplementer, config.RoleFixer} {
		o := lanePR(7, func(o *Facts) {
			o.CI, o.Conflict = issue.CIFailure, true
			o.Ledger.Attempts = []ledger.Attempt{{Role: role, Nit: true, From: "start", Head: "h", Outcome: ledger.OutcomeDone}}
		})

		if act := derive(o, decidetest.Limits); act.Kind != ActRestoreNits || !act.Free {
			t.Errorf("%s: %v (%s), free %t, want a free restore", role, act.Kind, act.Reason, act.Free)
		}
	}
}
