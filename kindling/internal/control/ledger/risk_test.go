package ledger

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// Rejects a verdict that never expires, one that expires on a rebase that kept
// the change, a risky mark that a fix drops, and a judge whose failures leave
// the change unmarked or forever unjudged.
func TestJudgedRisk(t *testing.T) {
	returned := reviewRow(config.RoleRiskyReviewer, OutcomeLowRisk, "h1")
	clean := endedRow("", OutcomeRebased, withFrom("h1"), withHead("h2"))
	resolved := doneRow(config.RoleResolver, withFrom("h1"), withHead("h2"))
	holds := reviewRow(config.RoleRechecker, OutcomeHolds, "h2")
	stale := reviewRow(config.RoleRechecker, OutcomeStale, "h2")
	released := endedRow("", OutcomeReleased)
	otherPlan := verdict(OutcomeRisky, "h1")
	otherPlan.PlanStarted = planStarted

	for _, tt := range []struct {
		name             string
		head             string
		ledger           []Attempt
		marked, unjudged bool
	}{
		{"nothing yet", "h1", nil, false, true},
		{"ordinary", "h1", []Attempt{verdict(OutcomeOrdinary, "h1")}, false, false},
		{"ordinary, then a fix", "h2", []Attempt{verdict(OutcomeOrdinary, "h1"), implemented("h2", 1)}, false, true},
		{"ordinary, then a clean rebase", "h2", []Attempt{verdict(OutcomeOrdinary, "h1"), clean}, false, false},
		{"ordinary, then a resolved rebase whose review holds", "h2", []Attempt{verdict(OutcomeOrdinary, "h1"), resolved, holds}, false, false},
		{"ordinary, then a resolved rebase whose review is stale", "h2", []Attempt{verdict(OutcomeOrdinary, "h1"), resolved, stale}, false, true},
		{"risky", "h1", []Attempt{verdict(OutcomeRisky, "h1")}, true, false},
		{"risky, then a fix", "h2", []Attempt{verdict(OutcomeRisky, "h1"), implemented("h2", 1)}, true, false},
		{"risky, then released", "h2", []Attempt{verdict(OutcomeRisky, "h1"), released, implemented("h2", 1)}, true, false},
		{"risky, then returned", "h1", []Attempt{verdict(OutcomeRisky, "h1"), returned}, false, false},
		{"returned, then a fix", "h2", []Attempt{verdict(OutcomeRisky, "h1"), returned, implemented("h2", 1)}, false, true},
		{"returned, then risky again", "h2", []Attempt{verdict(OutcomeRisky, "h1"), returned, verdict(OutcomeRisky, "h2")}, true, false},
		{"one failure", "h1", []Attempt{failedRow(config.RoleRiskJudge, "", withHead("h1"))}, false, true},
		{"repeated failures", "h1", []Attempt{failedRow(config.RoleRiskJudge, "", withHead("h1")), verdict(OutcomeTimeout, "h1")}, true, false},
		{"operator stops are not failures", "h1", []Attempt{operatorStoppedRow(config.RoleRiskJudge, withHead("h1")), operatorStoppedRow(config.RoleRiskJudge, withHead("h1"))}, false, true},
		{"failures on an earlier change", "h2", []Attempt{failedRow(config.RoleRiskJudge, "", withHead("h1")), failedRow(config.RoleRiskJudge, "", withHead("h1")), implemented("h2", 1)}, false, true},
		{"a verdict under another plan", "h1", []Attempt{otherPlan}, false, true},
	} {
		mark, unjudged := Ledger{Attempts: tt.ledger}.JudgedRisk(tt.head, time.Time{})
		if (mark != nil) != tt.marked || unjudged != tt.unjudged {
			t.Errorf("%s: marked %t, unjudged %t; want %t, %t", tt.name, mark != nil, unjudged, tt.marked, tt.unjudged)
		}
	}
}
