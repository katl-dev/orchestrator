package lane

import "github.com/katl-dev/orchestrator/kindling/internal/config"

// Place is where one issue stands under the capacity limits and in the merge
// order, as the Board read it. It is the only part of the Board a decision
// reads.
type Place struct {
	// Ahead is the pull request this one waits behind to be rebased, or zero:
	// it is in the merge lane and another lane member goes first.
	Ahead int
	// Unsettled says kindling has not yet seen every issue once since it
	// started, so the merge order and Ready are incomplete.
	Unsettled bool
	// OpenPRs counts the other issues holding a place under the cap on open
	// pull requests.
	OpenPRs int
	// P0 says the issue is exempt from the limits.
	P0 bool
	// Ready counts other issues ready for a first implementation with at least
	// this issue's effective priority.
	Ready int
}

// Full reports whether the cap on open pull requests leaves the issue no
// place. A cap of zero is none.
func (p Place) Full(openPRs int) bool {
	return openPRs != 0 && !p.P0 && p.OpenPRs >= openPRs
}

// Waiting counts the ready first implementations for which the cap has no
// place.
func (p Place) Waiting(openPRs int) int {
	return max(0, p.Ready-max(0, openPRs-p.OpenPRs))
}

// PlansHeld reports whether limits.planned_ahead holds the issue's first plan.
// It holds none without both limits.
func (p Place) PlansHeld(limits config.Limits) bool {
	return limits.PlannedAhead != 0 && limits.OpenPRs != 0 && !p.P0 &&
		(p.Unsettled || p.Waiting(limits.OpenPRs) >= limits.PlannedAhead)
}
