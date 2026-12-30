package ledger

import (
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// HeldBlockers returns the last grant's recorded blockers that have not been released.
func (l Ledger) HeldBlockers() []int {
	grant := l.LastGrant()
	if grant == nil {
		return nil
	}
	return grant.unreleasedBlockers()
}

// RecordedPrerequisites keeps evidence across releases because a release does
// not change what the kept head contains. The latest record of a blocker
// decides whether it counts.
func (l Ledger) RecordedPrerequisites() []int {
	var prerequisites []int
	for _, a := range l.Attempts {
		prerequisites = slices.DeleteFunc(prerequisites, func(n int) bool {
			return slices.Contains(a.ReleasedBlockers, n)
		})
		if a.Outcome != OutcomeDeferred && a.Outcome != OutcomeLinked {
			continue
		}
		blockers := a.unreleasedBlockers()
		prerequisites = mergeBlockers(slices.Concat(prerequisites, blockers))
	}
	return prerequisites
}

// ReleasedPrerequisite returns, when the ledger ends with the maintainer's
// release of a hold, the attempt whose prerequisite need led to that hold.
// Only the entries of the hold itself lie between them.
func (l Ledger) ReleasedPrerequisite() *Attempt {
	i := l.LastIndex()
	if i < 0 || l.Attempts[i].Outcome != OutcomeReleased {
		return nil
	}
	for i--; i >= 0; i-- {
		a := &l.Attempts[i]
		switch {
		case a.Class().OperatorStopped:
		case a.Outcome == OutcomeStopped || a.Outcome == OutcomeNotMechanical:
			if a.PrerequisiteStop() {
				return a
			}
			return nil
		case a.Outcome == OutcomeEscalated || a.Outcome == OutcomeRaised || a.Outcome == OutcomeRefused ||
			a.Role == config.RoleTriager || a.Role == config.RoleDiagnoser:
		default:
			return nil
		}
	}
	return nil
}

func (a *Attempt) PrerequisiteStop() bool {
	return a != nil && (a.Outcome == OutcomeStopped || a.Outcome == OutcomeNotMechanical) &&
		a.Class().Is(KindAuthor, KindReviewAttempt, KindJudge, KindMechanical, KindKindling) &&
		a.Need != nil && a.Need.Kind == NeedPrerequisite
}

// LinkedStops bounds waits introduced by mechanical jobs, which can run again
// on a new head without spending an author attempt.
func (l Ledger) LinkedStops(role string) int {
	var count int
	var previous *Attempt
	attempts := l.SinceRelease()
	for i := range attempts {
		a := &attempts[i]
		if a.Class().OperatorStopped {
			continue
		}
		if a.Outcome == OutcomeLinked && previous.PrerequisiteStop() && previous.Role == role {
			count++
		}
		previous = a
	}
	return count
}
