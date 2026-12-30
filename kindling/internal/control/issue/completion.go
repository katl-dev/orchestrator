package issue

import (
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// A Completion names either the merged PR or the attempt that decided to close.
type Completion struct {
	PR       int       `json:"pr,omitempty"`
	Decision time.Time `json:"decision,omitzero"`
}

type PendingCompletion struct {
	Completion
	Reopened int `json:"reopened"`
}

func (c Completion) Key() string {
	if c.PR != 0 {
		return fmt.Sprintf("pr:%d", c.PR)
	}
	return "decision:" + TimeKey(c.Decision)
}

func (l Ledger) LastCompletion() (*Attempt, int) {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if l.Attempts[i].CompletedIssue() {
			return &l.Attempts[i], i
		}
	}
	return nil, -1
}

func (l Ledger) afterCompletion() []Attempt {
	_, i := l.LastCompletion()
	return l.Attempts[i+1:]
}

func (l Ledger) SupersededPlan(p *Plan) bool {
	// Ledger order decides because the wall clock can move back between runs.
	// Started only identifies the planner row that wrote the plan.
	after := l.afterCompletion()
	if len(after) == len(l.Attempts) {
		return false // No completion.
	}
	return !slices.ContainsFunc(after, func(a Attempt) bool {
		return Authored(a, config.RolePlanner) && a.Outcome == OutcomeDone && a.Started.Equal(p.Started)
	})
}

func (l Ledger) CompletedPR(pr int) bool {
	return slices.ContainsFunc(l.Attempts, func(a Attempt) bool {
		return a.Completion != nil && a.Completion.PR >= pr
	})
}

// An open issue starts a new cycle after its merged PR was completed.
// Keep a newly observed merge visible so filing can still run.
func (l Ledger) WithoutCompletedPR(issue github.Issue, pr *github.PR) *github.PR {
	if issue.State == "open" && pr != nil && pr.Merged && l.CompletedPR(pr.Number) {
		return nil
	}
	return pr
}

func (l Ledger) HasCompletion(c Completion) bool {
	if c.PR != 0 {
		return l.CompletedPR(c.PR)
	}
	return slices.ContainsFunc(l.Attempts, func(a Attempt) bool {
		return a.Completion != nil && a.Completion.Decision.Equal(c.Decision)
	})
}

func (d *Document) RecordCompletion(c Completion) bool {
	if d.Ledger.HasCompletion(c) {
		return false
	}
	d.Ledger.Attempts = append(d.Ledger.Attempts, Attempt{
		Role: RoleKindling, Outcome: OutcomeCompleted, Completion: &c, Started: time.Now(),
	})
	return true
}
