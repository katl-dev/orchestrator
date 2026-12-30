package ledger

import (
	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

const CheckerFailedDetail = "checker failed"

func HarnessFailure(outcome string) bool {
	return outcome == OutcomeFailed || outcome == OutcomeTimeout || outcome == OutcomeAbandoned
}

// TrailingHarnessFailures counts consecutive harness failures since the last
// reset and reports whether all were architectural refusals or spread-only
// failures. An operator stop leaves the streak in force.
func (l Ledger) TrailingHarnessFailures() (n int, onlyArchRefusals bool) {
	cur := l.Current()
	onlyArchRefusals = true
	for i := len(cur) - 1; i >= 0; i-- {
		if !cur[i].Class().Active(KindAuthor, KindReviewAttempt, KindJudge, KindMechanical, KindClosureAttempt, KindKindling) ||
			config.Declared(cur[i].Role).FailuresExempt {
			continue
		}
		// The finder completed its turn. The checker directly after it
		// accounts for the failed review, including when startup abandons
		// both checkpoints from one verification.
		if a := cur[i]; a.Class().Is(KindReviewAttempt) && i+1 < len(cur) {
			checker := cur[i+1]
			if checker.Role == config.RoleChecker && checker.Head == a.Head && checker.PlanStarted.Equal(a.PlanStarted) &&
				(a.Outcome == OutcomeFailed && a.Detail == CheckerFailedDetail ||
					a.Outcome == OutcomeAbandoned && checker.Outcome == OutcomeAbandoned) {
				continue
			}
		}
		if !HarnessFailure(cur[i].Outcome) || cur[i].Outcome == OutcomeTimeout && cur[i].Need != nil {
			break
		}
		n++
		// A mixed review still uses the duplicate review's harness-failure policy.
		onlyArchRefusals = onlyArchRefusals && (cur[i].ArchRefused() || len(cur[i].SpreadCandidates) > 0 && !cur[i].MixedArchReview())
	}
	return n, n > 0 && onlyArchRefusals
}

// TrailingPushFailures counts missed pushes in the current ledger since the
// last delivered head.
func (l Ledger) TrailingPushFailures() int {
	cur := l.Current()
	n := 0
	for i := len(cur) - 1; i >= 0; i-- {
		a := cur[i]
		if !a.Class().Is(KindAuthor, KindReviewAttempt, KindJudge, KindMechanical, KindClosureAttempt, KindKindling) {
			continue
		}
		switch a.Outcome {
		case OutcomeRestored:
			return n
		case OutcomePushFailed:
			n++
		case OutcomeDone, OutcomeRebased:
			// A scout is done on a head it only read.
			if a.Head != "" && !a.Unchanged && (Writes(a.Role) || a.Outcome == OutcomeRebased) {
				return n
			}
		}
	}
	return n
}

// MaxHarnessFailures bounds consecutive failures, including when a harness is
// signed out or an architectural review keeps returning refused results.
const MaxHarnessFailures = 2
