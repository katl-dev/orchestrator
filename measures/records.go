// Package measures computes dollars per merged PR and the overhead shares from
// records, as one pure function, and exposes its output as gauges. The records
// and formulas are defined in docs/design/budget.md.
package measures

import (
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

// LaneNone is the lane of a line on an issue that no lane selects.
const LaneNone = "none"

// State is how far a ledger line has moved.
type State string

// The states of a ledger line, in the order a line moves through them.
const (
	StateOpen    State = "open"
	StateExpired State = "expired"
	StateEnded   State = "ended"
	StateSettled State = "settled"
)

// Settlement says what became of a settled line's result.
type Settlement string

// The settlements.
const (
	SettlementApplied Settlement = "applied"
	SettlementFenced  Settlement = "fenced"
)

// Outcome is how an attempt's result ended.
type Outcome string

// The outcomes.
const (
	OutcomeDone    Outcome = "done"
	OutcomeStopped Outcome = "stopped"
	OutcomeFailed  Outcome = "failed"
)

// LoadKind says why a model request had to be given its context.
type LoadKind string

// The load kinds.
const (
	LoadStart      LoadKind = "start"
	LoadResume     LoadKind = "resume"
	LoadCompaction LoadKind = "compaction"
)

// Line is the ledger line of one attempt on one issue it is charged to. An
// attempt's facts are read from the line on its primary issue; only Issue, Lane
// and Shares are read from the others.
type Line struct {
	Issue        int
	AttemptID    string
	Generation   int
	Role         string
	Profile      string // profile text
	Lane         string
	Shares       int // number of issues the attempt is shared between
	PrimaryIssue int
	State        State
	Settlement   Settlement
	Outcome      Outcome
	Need         string
	Granted      time.Time
	Ended        time.Time               // zero until the attempt ends
	Usage        map[string]agent.Tokens // by model ID
	Rates        map[string]agent.Price  // applied rates by model ID
	Spend        float64                 // recorded dollars for the whole attempt
	// UsageSequence is zero while the line holds no usage.
	UsageSequence int64
	UsageFinal    bool
}

// AttemptRow is what only the store keeps about one attempt.
type AttemptRow struct {
	AttemptID           string
	Compactions         int
	CompactionsObserved bool
	Loads               map[LoadKind]map[string]agent.Tokens // by model ID
	LoadsObserved       bool
	Sequence            int64
}

// MergedPR is a merged pull request and the issue of its WorkItem.
type MergedPR struct {
	Number int
	Issue  int
	Merged time.Time
}

// Records are the recorded inputs of Compute.
type Records struct {
	Lines     []Line
	Attempts  []AttemptRow
	MergedPRs []MergedPR
	Closed    map[int]bool // closed issues; an absent issue is open
	// UnattributedIssue holds the lines of attempts that serve no issue, or is
	// zero when there is none.
	UnattributedIssue int
}
