package issue

import (
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

type ClosureResult struct {
	Verdict      string                   `json:"verdict"`
	Reason       string                   `json:"reason"`
	Account      []RequirementDisposition `json:"account"`
	Replacements []ClosureReplacement     `json:"replacements"`
	Drafts       DraftSet                 `json:"drafts"`
}

type RequirementDisposition struct {
	Quote       string `json:"quote"`
	Disposition string `json:"disposition,omitempty"`
	Evidence    string `json:"evidence"`
	Issue       int    `json:"issue"`
	Draft       string `json:"draft"`
}

type ClosureReplacement struct {
	Issue    int    `json:"issue"`
	Revision string `json:"revision"`
	Body     string `json:"body"`
}

// SourceChanged refuses a closure whose source no longer has the scope that
// triage saw.
const SourceChanged = "The source issue scope changed after triage."

// RefusedDecision records a decision that kindling could not carry out.
func RefusedDecision(problem string) ledger.Attempt {
	return ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeRefused, Detail: problem, Started: time.Now()}
}

// Closing records moved work and decodes legacy closing markers.
type Closing struct {
	// Moved lists the issues that carry the closed issue's requirements. The
	// parent closes only once each is closed.
	Moved []int `json:"moved,omitempty"`
}
