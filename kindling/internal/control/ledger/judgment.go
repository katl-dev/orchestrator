package ledger

import (
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/roles"
)

const (
	OutcomeStructured  = "structured"
	OutcomeRestructure = "restructure"
	OutcomeMore        = "more"
)

// What an architectural judgment decides about an instance.
const (
	DecisionLeave       = "leave"
	DecisionConsolidate = "consolidate"
	DecisionIssue       = "issue"
)

type Location struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

type Instance struct {
	What       string                 `json:"what"`
	Added      Location               `json:"added"`
	Existing   []Location             `json:"existing"`
	Relation   string                 `json:"relation"`
	Risk       string                 `json:"risk"`
	Divergence string                 `json:"divergence"`
	Cost       string                 `json:"cost"`
	Decision   string                 `json:"decision"`
	Reason     string                 `json:"reason"`
	Revisit    string                 `json:"revisit"`
	Repair     *roles.OwnershipRepair `json:"repair"`
	Agreement  *Location              `json:"agreement"`
}

// ArchRefused reports whether the scout or the architectural judge ended on a
// refused result.
func (a Attempt) ArchRefused() bool {
	return a.Refused && (a.Role == config.RoleScout || a.Role == config.RoleArchitecture)
}

// MixedArchReview reports whether the attempt carries both repeated edits and
// scout duplicate candidates. Unlike a spread-only failure, a mixed failure
// leaves the duplicate candidates under their normal review and harness-failure policy.
func (a Attempt) MixedArchReview() bool {
	return len(a.SpreadCandidates) > 0 && a.Candidates > 0
}

// archRefusals counts refused scout and duplicate judgments for the kept
// change. Spread-only attempts settle their own candidates.
func archRefusals(l Ledger, head string, scope time.Time) (n int, last *Attempt) {
	for i := range l.Attempts {
		a := &l.Attempts[i]
		if !a.PlanStarted.Equal(scope) {
			continue
		}
		if len(a.SpreadCandidates) > 0 && !a.MixedArchReview() {
			continue
		}
		switch {
		case a.Role == config.RoleScout && a.Outcome == OutcomeDone && a.Class().Is(KindJudge),
			a.Role == config.RoleArchitecture && (a.Outcome == OutcomeMore || a.ArchJudgment()) && a.Class().Is(KindJudge):
			n, last = 0, nil
		case a.ArchRefused() && a.Class().Active(KindJudge) && l.KeptChange(head, a.Head):
			n++
			last = a
		}
	}
	return n, last
}

func (l Ledger) IncompleteArchitecture(head string, scope time.Time) *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.ExhaustedAdvisoryDelivery() &&
			a.PlanStarted.Equal(scope) && l.KeptChange(head, a.Head) {
			return a
		}
	}
	if n, last := archRefusals(l, head, scope); n >= MaxHarnessFailures {
		return last
	}
	return nil
}

// AdvisorySlots applies the ordinary retry allowance to each distinct stage.
func AdvisorySlots(member issues.SpendMember) int {
	switch member.Stage {
	case issues.SpendScout, issues.SpendWiderSearch, issues.SpendStructural, issues.SpendArchitecture:
		return MaxHarnessFailures
	}
	return 0
}

// AdvisoryDeliveryFailure is a spent advisory slot of a bound delivery.
func (a Attempt) AdvisoryDeliveryFailure() bool {
	return a.DeliveryGrant != nil && AdvisorySlots(a.DeliveryGrant.Member) != 0 &&
		(a.Refused || HarnessFailure(a.Outcome) || a.Outcome == OutcomeRefused ||
			a.Outcome == OutcomeStopped)
}

func (a Attempt) ExhaustedAdvisoryDelivery() bool {
	return a.AdvisoryDeliveryFailure() && a.DeliveryGrant.Slot >= AdvisorySlots(a.DeliveryGrant.Member)
}

func (l Ledger) AdvisoryDeliveryExhausted(step issues.SpendStep) bool {
	for _, a := range l.SinceRelease() {
		if a.ExhaustedAdvisoryDelivery() && a.DeliveryGrant.Sequence == step.Sequence &&
			a.DeliveryGrant.Member == step.Member &&
			a.DeliveryGrant.Binding.Scope == step.Binding.Scope && a.DeliveryGrant.Binding.Plan == step.Binding.Plan &&
			a.DeliveryGrant.Binding.PR == step.Binding.PR &&
			l.KeptChange(step.Binding.Head, a.Head) {
			return true
		}
	}
	return false
}

func (a Attempt) ArchJudgment() bool {
	return a.Role == config.RoleArchitecture && (a.Outcome == OutcomeStructured || a.Outcome == OutcomeRestructure)
}
