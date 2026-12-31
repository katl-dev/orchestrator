package issue

import (
	"time"

	"github.com/katl-dev/orchestrator/roles"
)

// Plan is a plan for an issue. Started identifies the planner attempt that
// wrote it, so the ledger can match that plan even after it is superseded.
type Plan struct {
	ExcludedOutcome string    `json:"excluded_outcome,omitempty"`
	Started         time.Time `json:"started"`
	Profile         string    `json:"profile"`
	Text            string    `json:"text"`
	// Base is the default-branch commit the planner's checkout held. Older plans leave it empty.
	Base string `json:"base,omitempty"`
	// Owners keeps the planner's version beside the author's for comparison.
	Owners *roles.DecisionOwners `json:"decision_owners,omitempty"`
}
