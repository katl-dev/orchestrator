package ledger

import (
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// Triage is the triager's decision on how a blocked issue proceeds.
type Triage struct {
	Evidence string `json:"evidence,omitempty"`
	Action   string `json:"action"` // one of the triage constants
	Reason   string `json:"reason"` // what blocks the issue
	Summary  string `json:"summary,omitempty"`
	Why      string `json:"why,omitempty"`
	Do       string `json:"do,omitempty"`
	Category string `json:"category,omitempty"`
	Issue    int    `json:"issue"` // legacy existing decisions
	Title    string `json:"title"` // filing decisions: the issue to open
	Body     string `json:"body"`
	// Defect applies to filing decisions. An empty value in an older entry
	// counts as defectNone.
	Defect    string `json:"defect"`
	BlockedBy []int  `json:"blocked_by,omitempty"` // open prerequisites of the source or the filed issue
	// ReleaseDependants names open issues that wait on the source and need
	// nothing that stays on it. It applies to TriageSplit and TriageExisting.
	ReleaseDependants []int      `json:"release_dependants,omitempty"`
	Guidance          string     `json:"guidance,omitempty"`
	MovedOutcome      string     `json:"moved_outcome,omitempty"`
	ReplacementBody   string     `json:"replacement_body,omitempty"`
	PRDisposition     string     `json:"pr_disposition,omitempty"`
	KindlingChange    bool       `json:"kindling_change"`
	Narrowing         *Narrowing `json:"narrowing,omitempty"`
}

// Narrowing is the triager's account of a checked reduction in scope.
type Narrowing struct {
	Obligation  string `json:"obligation"`
	Finding     string `json:"finding"`
	Exclusion   string `json:"exclusion"`
	Reason      string `json:"reason"`
	Remaining   string `json:"remaining"`
	Requirement string `json:"requirement"`
}

const (
	TriageClose      = "close_issue"
	TriageChange     = "change"
	TriageRedo       = "redo"
	TriageSplit      = "split"
	PrKeep           = "keep"
	PrClose          = "close"
	TriageRetry      = "retry"      // nothing blocks it any more
	TriageExisting   = "existing"   // open issues resolve it
	TriageTask       = "task"       // a new task resolves it
	TriageDesign     = "design"     // a new design issue resolves it
	TriageMaintainer = "maintainer" // only the maintainer can
)

func (t Triage) Replans() bool {
	return t.Action == TriageChange || t.Action == TriageRedo || t.Action == TriageSplit
}

func (t Triage) ExistingBlockers() []int {
	return mergeBlockers(t.BlockedBy, t.Issue)
}

// TriageTarget identifies the evidence shown to the triager. The controller
// supplies it independently of the model's choice of disposition.
type TriageTarget struct {
	NarrowingOffered bool      `json:"narrowing_offered,omitempty"`
	ReviewStarted    time.Time `json:"review_started,omitzero"`
	Requirement      time.Time `json:"requirement,omitzero"`
	AllowFiling      bool      `json:"allow_filing,omitempty"`
	ReplacementScope string    `json:"replacement_scope,omitempty"`
	SourceScope      string    `json:"source_scope,omitempty"`
	Stop             string    `json:"stop,omitempty"`
	PlanStarted      time.Time `json:"plan_started,omitzero"`
	PR               int       `json:"pr,omitempty"`
	Head             string    `json:"head,omitempty"`
}

type ReplanCompletion struct {
	Narrowed      bool      `json:"narrowed,omitempty"`
	TriageStarted time.Time `json:"triage_started"`
	Blocker       int       `json:"blocker,omitempty"`
	Blockers      []int     `json:"blockers,omitempty"`
	SplitPart     int       `json:"split_part,omitempty"` // evidence even if the part never blocked the source
}

// Replan finds the active replan decision, including across a release, and
// its successful planner entry. Closing the issue ends the replan.
func (l Ledger) Replan() (decision, planned *Attempt) {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := &l.Attempts[i]
		if a.CompletedIssue() {
			break
		}
		if a.Replan != nil {
			for j := i; j >= 0; j-- {
				d := &l.Attempts[j]
				if d.CompletedIssue() {
					break
				}
				// An entry can be its own decision: kindling's plan before triage.
				if d.Triage != nil && d.Started.Equal(a.Replan.TriageStarted) {
					return d, planned
				}
			}
			return nil, nil
		}
		if planned == nil && Authored(*a, config.RolePlanner) && a.Outcome == OutcomeDone {
			planned = a
		}
	}
	return nil, nil
}

// Triages counts the triager's attempts since the last release or legacy final
// hold, before credit for landed splits.
func (l Ledger) Triages() int { return l.RunsSinceRelease(config.RoleTriager) }

func (l Ledger) FinalLinks() int {
	n := 0
	for _, a := range l.triageWindow() {
		if a.Role == config.RoleTriager && a.Final && a.Outcome == OutcomeDone && a.Class().Active(KindJudge) &&
			a.Triage != nil && a.Triage.Action == TriageExisting {
			n++
		}
	}
	return n
}

// SplitParts returns the issue that stands for each applied split in the
// triage window, once per triager attempt even if its completion was replayed.
func (l Ledger) SplitParts() []int {
	partsByStart := map[time.Time]int{}
	var parts []int
	for _, a := range slices.Backward(l.triageWindow()) {
		if c := a.Replan; c != nil {
			key := c.TriageStarted.UTC()
			if partsByStart[key] == 0 {
				part := c.SplitPart
				if part == 0 {
					// Older completions identify a part only through a single blocker.
					if blockers := a.RecordedBlockers(); len(blockers) == 1 {
						part = blockers[0]
					}
				}
				partsByStart[key] = part
			}
		}
		if a.Role == config.RoleTriager && a.Purpose != PurposeCeilingTriage && a.Outcome == OutcomeDone && a.Triage != nil && a.Triage.Action == TriageSplit {
			key := a.Started.UTC()
			if part := partsByStart[key]; part > 0 {
				parts = append(parts, part)
				delete(partsByStart, key)
			}
		}
	}
	return parts
}

func (l Ledger) RunsSinceRelease(role string) int {
	n := 0
	for _, a := range l.triageWindow() {
		if a.Role == role && a.Class().Active(KindJudge) {
			n++
		}
	}
	return n
}

func (l Ledger) triageWindow() []Attempt {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Outcome == OutcomeReleased || a.Outcome == OutcomeStuck && a.Final {
			return l.Attempts[i+1:]
		}
	}
	return l.Attempts
}
