package ledger

import (
	"time"
)

// Statement is what the maintainer is told when an issue becomes Action
// needed. A hold the maintainer applied by hand has only Cause and Raised.
type Statement struct {
	Summary  string    `json:"summary"`  // one line: what is missing
	Blocks   string    `json:"blocks"`   // what cannot proceed and what was tried
	Why      string    `json:"why"`      // why the orchestrator cannot resolve it
	Do       string    `json:"do"`       // the steps
	Category string    `json:"category"` // access, spend, requirement, outside or installation
	Cause    string    `json:"cause"`    // one of the cause constants
	Raised   time.Time `json:"raised"`   // Started of the ledger entry that raised it: the comment's key
	URL      string    `json:"url"`      // the statement comment
}

const (
	CauseNeed     = "need"
	CauseStopped  = "stopped"
	CauseTriage   = "triage"
	CauseHarness  = "harness"
	CauseRefused  = "refused" // attempts ran and kindling refused their results
	CauseDelivery = "delivery"
	CauseBudget   = "budget"
	CauseSpend    = "spend"
	CauseCeiling  = "ceiling"
	CauseManual   = "manual"
	// CauseParent: a sub-issue was closed without being done.
	CauseParent = "parent"
	// CauseDrafts: the drafts of a merged design cannot be filed.
	CauseDrafts           = "drafts"
	CauseSpike            = "spike"
	CauseUnassignedDrafts = "unassigned-drafts"
	CauseDesignReview     = "design-review"
)

const (
	CategoryInstallation = "installation"
	CategoryRequirement  = "requirement"
	RequirementLocal     = "local"
	RequirementReserved  = "reserved"
)
