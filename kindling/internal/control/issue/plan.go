package issue

import (
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

func (l Ledger) PlanApplication(started time.Time) *Attempt {
	if started.IsZero() {
		return nil
	}
	for i := range l.Attempts {
		a := &l.Attempts[i]
		if a.Class().Is(KindAuthor) && a.Role == config.RoleImplementer && a.Outcome == OutcomeDone && a.Head != "" && a.PlanStarted.Equal(started) {
			return a
		}
	}
	return nil
}

// LastPlanned returns the planner attempt that wrote the latest plan.
func (l Ledger) LastPlanned() *Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if a := &l.Attempts[i]; Authored(*a, config.RolePlanner) && a.Outcome == OutcomeDone {
			return a
		}
	}
	return nil
}

// Plan is a plan for an issue. Started identifies the planner attempt that
// wrote it, so the ledger can match that plan even after it is superseded.
type Plan struct {
	ExcludedOutcome string    `json:"excluded_outcome,omitempty"`
	Started         time.Time `json:"started"`
	Profile         string    `json:"profile"`
	Text            string    `json:"text"`
	// Base is the default-branch commit the planner's checkout held. Older plans leave it empty.
	Base string `json:"base,omitempty"`
}
