package ledger

import (
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// FixerFailed reports whether the fixer was run on head since the issue was last
// stuck and did not produce a head that passed the checks.
func (l Ledger) FixerFailed(head string) bool {
	for _, a := range l.Current() {
		if a.Role == config.RoleFixer && a.From == head && a.Outcome != OutcomeDone && a.Class().Active(KindMechanical) {
			return true
		}
	}
	return false
}

// FailedRebaseRepair finds the failed fixer recorded in the same delivery
// batch as a rebase. A delivery explicitly identifies its failed fixer.
// Older clean deliveries were constructed after the fixer finished, whereas
// a resolver's delivery preceded its fixer and must match its starting head.
// Mere adjacency to an undelivered repair does not establish a connection.
func (l Ledger) FailedRebaseRepair(head string) *Attempt {
	attempts := l.SinceRelease()
	for i := len(attempts) - 2; i >= 0; i-- {
		delivery, fixer := attempts[i], &attempts[i+1]
		if delivery.Head == head && delivery.Rewrote() &&
			(delivery.Role == RoleKindling && delivery.Outcome == OutcomeRebased ||
				delivery.Role == config.RoleResolver && delivery.Outcome == OutcomeDone) &&
			fixer.Role == config.RoleFixer && fixer.Class().Is(KindMechanical) && fixer.Outcome != OutcomeDone {
			if delivery.RebaseRepair != nil {
				if !delivery.RebaseRepair.IsZero() && delivery.RebaseRepair.Equal(fixer.Started) {
					return fixer
				}
			} else if delivery.Role == RoleKindling && !fixer.Started.IsZero() && delivery.Started.After(fixer.Started) ||
				delivery.Role == config.RoleResolver && delivery.Head == fixer.From && fixer.Started.After(delivery.Started) {
				return fixer
			}
		}
	}
	return nil
}

// ResolverGaveUp reports whether the resolver tried to rebase head and did not
// produce a head that passed the checks.
func (l Ledger) ResolverGaveUp(head string) bool {
	for _, a := range l.Current() {
		if a.Role == config.RoleResolver && a.From == head && a.Outcome != OutcomeDone && a.Class().Active(KindMechanical) {
			return true
		}
	}
	return false
}

// OwesCodeReview reads the latest delivered author's requirement across the
// whole ledger. A maintainer's commit can break the head's rewrite chain.
func (l Ledger) OwesCodeReview() bool {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.Outcome != OutcomeDone || a.Head == "" || !a.Class().Is(KindAuthor) ||
			(a.Role != config.RoleImplementer && a.Role != config.RoleDesigner) {
			continue
		}
		// Designers had their own role before launches recorded turns. Treat
		// an implementer row without turns as a legacy designer row.
		return a.ContinuesCodeHead || a.Role == config.RoleImplementer && len(a.Turns) > 0
	}
	return false
}

// Undelivered attempts have no head. Look only as far back as the rewrite or
// rejection of this head, retaining the evidence across a hold release.
func (l Ledger) AuthorEndedAfterFailedCheck(head, role string) bool {
	for _, a := range slices.Backward(l.Attempts) {
		class := a.Class()
		if a.Head == head && (a.Rewrote() ||
			class.Is(KindReviewAttempt) && (a.Outcome == OutcomeChanges || a.Outcome == OutcomeDesign)) {
			return false
		}
		if !Authored(a, role) || class.OperatorStopped {
			continue
		}
		switch a.Outcome {
		case OutcomeDone, OutcomePushing, OutcomePushFailed, OutcomeNoChanges, OutcomeMet, OutcomeMetUnchecked:
			return false
		}
		return (a.FixRounds != nil && *a.FixRounds > 0) || (a.Outcome == OutcomeChecksFailed && !a.Refused)
	}
	return false
}

// Rewrote reports whether the attempt pushed a mechanical rewrite of From,
// by rebasing the change or making its nits. The implementer's own conflict
// resolution is a new change and records no From.
func (a Attempt) Rewrote() bool {
	return !a.Unchanged && a.From != "" && a.Head != "" && (a.Outcome == OutcomeRebased || a.Outcome == OutcomeDone)
}

// NitDelivery returns the nit delivery whose approved start head can be restored.
func (l Ledger) NitDelivery(head string) *Attempt {
	for _, a := range slices.Backward(l.Attempts) {
		if a.Class().Is(KindNit) && a.Outcome == OutcomeDone && a.Head == head && a.From != "" {
			return &a
		}
	}
	return nil
}

// RebasedTo reports whether head is a pull request rebased onto its base.
func (l Ledger) RebasedTo(head string) bool {
	for _, a := range l.Attempts {
		if a.Rewrote() && a.Head == head {
			return true
		}
	}
	return false
}

// RewriteOf reports whether head was produced from reviewed by one or more
// rebases that did not change what the PR does.
func (l Ledger) RewriteOf(head, reviewed string) bool {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := l.Attempts[i]; a.Head == head && a.Rewrote() && a.From != head {
			return a.From == reviewed || l.RewriteOf(a.From, reviewed)
		}
	}
	return false
}

// KeptChange follows rewrites known to have preserved the scouted change.
func (l Ledger) KeptChange(head, scouted string) bool {
	if head == scouted {
		return true
	}
	holds := false
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Head != head {
			continue
		}
		if a.Role == config.RoleRechecker && a.Outcome == OutcomeHolds {
			holds = true
		}
		if a.Rewrote() && a.From != head {
			if a.Outcome != OutcomeRebased && !a.Class().Is(KindNit) && !holds {
				return false
			}
			head, holds = a.From, false
			if head == scouted {
				return true
			}
		}
	}
	return false
}

// RecheckRefused reports whether a recheck of head since the issue was last
// stuck ended without finding that the review still holds.
func (l Ledger) RecheckRefused(head string, planStarted time.Time) bool {
	for _, a := range l.Current() {
		if a.Head == head && a.PlanStarted.Equal(planStarted) && a.refusedRecheck() {
			return true
		}
	}
	return false
}

func (a Attempt) refusedRecheck() bool {
	return a.Role == config.RoleRechecker && a.Outcome != OutcomeHolds && a.Class().Active(KindJudge)
}
