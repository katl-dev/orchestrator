package control

import (
	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/review/spread"
)

// Observation is everything kindling knows about one issue, read from GitHub
// and the issue store on each reconcile: the Facts the rule decides from, and
// what only carrying out a step and ordering merges read.
type Observation struct {
	decide.Facts

	LabelCopies []string // labels kindling recorded as its copies on pr
	// Overlap holds current movement and complete changed-directory facts.
	Overlap          spread.OverlapHead
	SpendRisky       bool   // the class that chose Spend's allowances
	InterruptedGroup string // commit for an interruption to record, when known
	// Change identifies the head's change when Own is not empty.
	Change            string
	ArchitectureStats status.ArchitectureStats
	Spread            consolidation.Filing
	// UnassignedDrafts are stored follow-ups needing a maintainer's decision
	// when the merged head has no recorded author.
	UnassignedDrafts []issue.Draft
}
