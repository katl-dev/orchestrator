package ledger

import "github.com/katl-dev/orchestrator/issues"

// CoveredHoldPRs returns the pull requests recorded for the hold a records,
// starting with PR and including records written before AdditionalHoldPRs was
// added.
func (a *Attempt) CoveredHoldPRs() []int {
	return issues.CoveredHoldPRs(a.PR, a.AdditionalHoldPRs)
}
