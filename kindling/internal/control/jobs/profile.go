package jobs

import "github.com/katl-dev/orchestrator/kindling/internal/control/ledger"

// Escalate picks a role's profile: one step along its list for each attempt
// of the role in a row, since its allowance was last granted, that gave no result.
func Escalate(l ledger.Ledger, role string, profiles []string, misses int) string {
	cur := l.Current()
	failures := 0
	for i := len(cur) - 1; i >= 0; i-- {
		if cur[i].Role != role || !cur[i].Class().Active(ledger.KindAuthor, ledger.KindReviewAttempt, ledger.KindJudge, ledger.KindMechanical, ledger.KindClosureAttempt, ledger.KindKindling) {
			continue
		}
		if !ledger.HarnessFailure(cur[i].Outcome) {
			break
		}
		failures++
	}
	return profiles[min(failures+misses, len(profiles)-1)]
}
