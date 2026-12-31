package ledger

import (
	"iter"
	"time"
)

// RebaseJob groups the resolver, repair and confirmed delivery of one replay.
type RebaseJob struct {
	Started     time.Time `json:"started"`
	PR          int       `json:"pr"`
	From        string    `json:"from"`
	Base        string    `json:"base"`
	Predecessor string    `json:"predecessor,omitempty"`
	Final       bool      `json:"final,omitempty"`
}

// NarrowingUsed includes a decision that crossed after the planner started.
func (l Ledger) NarrowingUsed() bool {
	for range l.NarrowedReplans() {
		return true
	}
	return false
}

// NarrowedReplans yields applied narrowings in the current allowance.
func (l Ledger) NarrowedReplans() iter.Seq[Attempt] {
	return func(yield func(Attempt) bool) {
		for _, a := range l.SinceRelease() {
			if a.Replan != nil && a.Replan.Narrowed && !yield(a) {
				return
			}
		}
	}
}

// RejectedSinceRelease reports whether the named review granted in this
// allowance ended in a rejection.
func (l Ledger) RejectedSinceRelease(id string) bool {
	for _, a := range l.SinceRelease() {
		if Reviews(a.Role) && !a.Plan && a.Outcome == OutcomeChanges && !a.Started.IsZero() && TimeKey(a.Started) == id {
			return true
		}
	}
	return false
}
