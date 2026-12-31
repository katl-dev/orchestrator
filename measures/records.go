// Package measures computes dollars per merged PR and overhead shares from
// attempt records and GitHub facts and exposes the results as gauges. The
// records and formulas are defined in docs/design/budget.md.
package measures

import (
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

// State is how far an attempt has moved.
type State string

// The states of an attempt, in the order it moves through them.
const (
	StateOpen    State = "open"
	StateExpired State = "expired"
	StateEnded   State = "ended"
	StateSettled State = "settled"
)

// Settlement says what became of a settled attempt's result.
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

// Mechanical delivery stops have these needs in place of an agent's typed need.
const (
	NeedNoProgress = "no_progress"
	NeedRoundLimit = "round_limit"
)

// Valid reports whether the outcome classifies a completed attempt.
func (o Outcome) Valid() bool {
	switch o {
	case OutcomeDone, OutcomeStopped, OutcomeFailed:
		return true
	default:
		return false
	}
}

// Attempt holds the facts recorded for one attempt.
type Attempt struct {
	ID                  string
	Generation          int64
	Role                string
	Profile             string
	Issues              []int // issues charged, if any
	State               State
	Settlement          Settlement
	Outcome             Outcome
	Need                string
	Granted             time.Time
	Ended               time.Time
	Usage               map[string]agent.Tokens // by model ID
	UsageSequence       int64                   // zero while the attempt holds no usage
	UsageFinal          bool
	Rates               map[string]agent.Price // by model ID
	Compactions         int
	CompactionsObserved bool
	Loads               map[agent.LoadKind]map[string]agent.Tokens // by model ID
	LoadsObserved       bool
}

// MergedPR is a merged pull request and the issue of its WorkItem.
type MergedPR struct {
	Number int
	Issue  int
	Merged time.Time
}

// Runner holds the runner measurements from its last sync.
type Runner struct {
	Name              string
	RemovalFailures   int
	DiskBytes         map[string]int64
	DiskOrphans       map[string]int64
	CredentialMatches map[string]int64
}

// MergeHead holds one head's queue observations, including its merge if it merged.
type MergeHead struct {
	Number        int
	Ready, Merged time.Time
	Enqueues      int
	Removals      []QueueRemoval
}

type QueueRemoval struct {
	At              time.Time
	Reason, Verdict string
}

// Records are the inputs of the exporter.
type Records struct {
	Reviews    ReviewRecords
	Attempts   []Attempt
	Runners    []Runner
	MergedPRs  []MergedPR
	MergeHeads []MergeHead
	Closed     map[int]bool // closed issues; an absent issue is open
}
