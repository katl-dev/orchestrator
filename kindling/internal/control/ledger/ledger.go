package ledger

import (
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

type Ledger struct {
	DeliveryWaits []DeliveryWait `json:"delivery_waits,omitempty"`
	Ceiling       *Ceiling       `json:"ceiling,omitempty"` // bound for the allowance and raised at most once on a risk mark
	Attempts      []Attempt      `json:"attempts"`
	// Writers holds head profiles from ledgers that recorded them separately.
	Writers map[string]string `json:"writers,omitempty"`
}

// ReleasedFilingHold identifies the hold associated with the latest release.
func (l Ledger) ReleasedFilingHold(head string) bool {
	for i := len(l.Attempts) - 1; i > 0; i-- {
		if l.Attempts[i].Outcome != OutcomeReleased {
			continue
		}
		hold := l.Attempts[i-1]
		return hold.Outcome == OutcomeEscalated && hold.Head == head &&
			hold.Statement != nil && hold.Statement.Cause == CauseDrafts
	}
	return false
}

// Current begins after the last deferral, release, completion or
// old hold, within the attempts SinceRelease returns. Profile choice and review
// rounds start fresh after a deferral; the allowance does not (see
// attemptAllowance).
func (l Ledger) Current() []Attempt {
	attempts := l.SinceRelease()
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].Outcome == OutcomeDeferred || attempts[i].CompletedIssue() || attempts[i].Replan != nil && attempts[i].Purpose == PurposeCeilingTriage {
			return attempts[i+1:]
		}
	}
	return attempts
}

// SinceRelease returns the entries since the last release or legacy hold.
// Reopening an issue closed as met does not end it, so spending and the
// triage History carry across a reopen.
func (l Ledger) SinceRelease() []Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Outcome == OutcomeReleased || a.Outcome == OutcomeStuck {
			return l.Attempts[i+1:]
		}
	}
	return l.Attempts
}

// RecordedSpend uses the cost saved at the time of each grant's launches.
func (l Ledger) RecordedSpend() float64 {
	return (Ledger{Attempts: l.SinceRelease()}).TotalSpend()
}

// LastGrant preserves the link to a blocker across holds and operator stops.
// An intervening attempt means the issue has already proceeded past the grant.
func (l Ledger) LastGrant() *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.Class().OperatorStopped {
			continue
		}
		switch a.Outcome {
		case OutcomeRaised, OutcomeEscalated, OutcomeReleased:
		default:
			return a
		}
	}
	return nil
}

// Deferral returns the last deferral still waiting for an author and the
// triager's or diagnoser's decision that led to it, when the ledger holds it.
// A replan supersedes earlier guidance for the planner. A completion ends
// the deferral for every role.
func (l Ledger) Deferral(role string) (deferred, decision *Attempt) {
	attempts := l.SinceRelease()
	for i := len(attempts) - 1; i >= 0; i-- {
		a := &attempts[i]
		if a.Class().OperatorStopped {
			continue
		}
		if a.CompletedIssue() || Authored(*a, role) || role == config.RolePlanner && a.Outcome == OutcomeReplanned {
			return nil, nil
		}
		if a.Outcome == OutcomeDeferred {
			prior := Ledger{Attempts: attempts[:i]}.Last()
			if prior != nil && (prior.Role == config.RoleTriager || prior.Role == config.RoleDiagnoser) {
				return a, prior
			}
			return a, nil
		}
	}
	return nil, nil
}

func (l Ledger) LastIndex() int {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if !l.Attempts[i].Class().OperatorStopped && l.Attempts[i].Purpose != PurposeEpicSplit {
			return i
		}
	}
	return -1
}

func (l Ledger) Last() *Attempt {
	if i := l.LastIndex(); i >= 0 {
		return &l.Attempts[i]
	}
	return nil
}

// BeforeTriage is the ledger without the triage decisions, their assessments
// and refusals that end it, which is the history the stop being triaged left.
func (l Ledger) BeforeTriage() Ledger {
	for i := l.LastIndex(); i >= 0; i = l.LastIndex() {
		a := l.Attempts[i]
		if a.Role != config.RoleTriager && a.Outcome != OutcomeRefused && a.ClosureFor.IsZero() {
			break
		}
		l.Attempts = l.Attempts[:i]
	}
	return l
}

func (l Ledger) Raised() bool {
	last := l.Last()
	return last != nil && last.Outcome == OutcomeRaised
}

// Escalated reports whether the ledger ends with a recorded hold.
func (l Ledger) Escalated() bool {
	last := l.Last()
	return last != nil && last.Outcome == OutcomeEscalated
}

func (l Ledger) TotalSpend() float64 {
	var s float64
	for _, a := range l.Attempts {
		s += a.Cost
	}
	return s
}

// CurrentAttempts counts the attempts in role since the issue was last stuck.
func (l Ledger) CurrentAttempts(role string) int {
	if fault, _ := l.CeilingFault(); fault != nil {
		l.Attempts = slices.DeleteFunc(slices.Clone(l.Attempts), func(a Attempt) bool {
			return a.Started.Equal(fault.Started)
		})
	}
	return countAttempts(l.Current(), role)
}

func (l Ledger) SpentAttempts(role string) int {
	if l.CeilingRemainder() != nil {
		return l.RemainderRuns(role)
	}
	return countAttempts(l.SinceRelease(), role)
}

func countAttempts(attempts []Attempt, role string) int {
	n := 0
	for _, a := range attempts {
		if Authored(a, role) && !a.Class().OperatorStopped && a.Purpose != PurposeCeilingRecovery {
			n++
		}
	}
	return n
}

// SincePlan visits matching attempts in the current plan cycle. For entries
// without a plan identity, the last successful planner entry starts the cycle.
func (l Ledger) SincePlan(planStarted time.Time, match func(Attempt) bool) int {
	current := l.Current()
	if planStarted.IsZero() {
		for i := len(current) - 1; i >= 0; i-- {
			if Authored(current[i], config.RolePlanner) && !current[i].Class().OperatorStopped {
				current = current[i+1:]
				break
			}
		}
	}
	count := 0
	for _, a := range current {
		if a.PlanStarted.Equal(planStarted) && match(a) {
			count++
		}
	}
	return count
}

func (l Ledger) Rejections(planStarted time.Time, author string) (count int, latest string) {
	rounds, latest := l.RejectionRounds(planStarted, author, 0)
	return len(rounds), latest
}

// RejectionRounds returns the review attempts counted by convergence policy.
// A legacy attempt without a PR number needs its matching review on that PR
// before its findings can establish scope evidence.
func (l Ledger) RejectionRounds(planStarted time.Time, author string, pr int) (rounds []Attempt, latest string) {
	answered := true // The first rejection uses a round of its own.
	if fault, grants := l.CeilingFault(); fault != nil {
		// A ceiling fault consumes no new review cycle. Keep the earlier
		// rounds, excluding at most the one rejected verdict being replaced.
		// The other affected attempts explain the spend, not the allowance.
		var replaced *Attempt
		if d := fault.CeilingDiagnosis; d.Role == config.RoleReviewer {
			history := l.SinceRelease()
			before := history[:len(history)-len(grants)-1]
			for _, a := range slices.Backward(before) {
				if !Reviews(a.Role) || a.Plan || a.Class().OperatorStopped || a.Head != d.Head || !a.PlanStarted.Equal(d.Plan) {
					continue
				}
				switch a.Outcome {
				case OutcomeChanges, OutcomeDesign:
					if slices.ContainsFunc(d.Affected, a.Started.Equal) {
						replaced = &a
					}
				case OutcomeApprove:
				default:
					continue
				}
				break
			}
		}
		l.Attempts = slices.DeleteFunc(slices.Clone(l.Attempts), func(a Attempt) bool {
			return a.Started.Equal(fault.Started) ||
				replaced != nil && a.Started.Equal(replaced.Started)
		})
	}
	l.SincePlan(planStarted, func(a Attempt) bool {
		if Authored(a, author) && a.Outcome == OutcomeDone && a.Head != "" {
			answered = true
		}
		if !a.Class().Active(KindReviewAttempt) || a.Plan || pr != 0 && a.PR != 0 && a.PR != pr || (a.Outcome != OutcomeChanges && a.Outcome != OutcomeDesign) {
			return false
		}
		if answered {
			rounds = append(rounds, a)
		}
		answered = false
		latest = a.Outcome
		return false
	})
	return rounds, latest
}

// LastDesigned returns the latest attempt in the whole ledger, not only the
// current one, that pushed a designer head, or nil. Its drafts are the ones in
// force.
func (l Ledger) LastDesigned() *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := &l.Attempts[i]; Authored(*a, config.RoleDesigner) && a.Outcome == OutcomeDone && a.Head != "" {
			return a
		}
	}
	return nil
}

// FollowUpAttempts returns the attempts of an issue that is not a design whose
// follow-ups are in force, oldest first: the latest implementer attempt in the
// ledger after the last completion that pushed a head, which replaces
// the set, then each fixer attempt that pushed a head after it, which adds to
// it.
func (l Ledger) FollowUpAttempts() []Attempt {
	pushed := func(a Attempt, role string) bool {
		return a.Class().Is(KindAuthor, KindMechanical) && a.Role == role && a.Outcome == OutcomeDone && a.Head != ""
	}
	start := -1
	attempts := l.AfterCompletion()
	for i := len(attempts) - 1; i >= 0 && start < 0; i-- {
		if pushed(attempts[i], config.RoleImplementer) {
			start = i
		}
	}
	if start < 0 {
		return nil
	}
	found := []Attempt{attempts[start]}
	for _, a := range attempts[start+1:] {
		if pushed(a, config.RoleFixer) {
			found = append(found, a)
		}
	}
	return found
}

// SessionBaseline returns a session's cumulative usage when it last ended.
func (l Ledger) SessionBaseline(session string) []agent.Usage {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if l.Attempts[i].Session == session {
			return l.Attempts[i].SessionUsage
		}
	}
	return nil
}
