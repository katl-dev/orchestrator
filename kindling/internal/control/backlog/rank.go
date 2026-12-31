// Package backlog owns what the open issues of one complete poll say of each
// other: the blockers each inherits, the order they rank in, the chains they
// wait in and where selected work stalls. It reads nothing and keeps nothing but
// the order a Ranking holds for its caller.
// Which issues are selected and why a blocker cannot be worked are the
// caller's, which passes them in. It imports issue, leaf packages and the
// GitHub types, and never control or a job package.
package backlog

import (
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Priority is an issue's scheduling priority, higher first.
type Priority int

const (
	Unprioritised Priority = iota
	P3
	P2
	P1
	P0
)

var priorityOptions = [...]string{P0: issue.PriorityP0, P1: issue.PriorityP1, P2: issue.PriorityP2, P3: issue.PriorityP3}

// Option is the priority field option that gives p, or "" for none.
func (p Priority) Option() string { return priorityOptions[p] }

// ExplicitPriority is the priority the issue's own field gives it.
func ExplicitPriority(i github.Issue) Priority {
	if n := slices.Index(priorityOptions[:], i.FieldOption(issue.PriorityField)); n > 0 {
		return Priority(n)
	}
	return Unprioritised
}

// Progress orders work within a priority band. The zero value is ready work.
type Progress int

const (
	InFlight Progress = iota - 1
	ReadyToImplement
	NeedsPlan
)

// Deliberate duplication: controlplane/order.go (Progress, WorkOrder) uses the
// same issue rank with the release keys added. Joining them is worth it once
// kindling ranks through controlplane or the Scope controller replaces this
// scheduler.
//
// Key orders p0 ahead of other work. Within either priority band, work in
// flight goes first, then work ready to implement, then work needing a plan.
// Ties go to effective priority, selected dependants and issue number.
type Key struct {
	Number   int
	Progress Progress
	Priority Priority
	Unblocks int
}

// Before reports whether a ranks ahead of b.
func (a Key) Before(b Key) bool {
	switch {
	case (a.Priority == P0) != (b.Priority == P0):
		return a.Priority == P0
	case a.Progress != b.Progress:
		return a.Progress < b.Progress
	case a.Priority != b.Priority:
		return a.Priority > b.Priority
	case a.Unblocks != b.Unblocks:
		return a.Unblocks > b.Unblocks
	}
	return a.Number < b.Number
}

// Keys includes all open local issues, including holders whose issues are
// no longer selected. Only selected waiters contribute to the tie-break.
func Keys(issues []github.Issue, selected map[int]bool, progress map[int]Progress, blockedBy map[int][]int) map[int]Key {
	keys := make(map[int]Key, len(issues))
	for _, i := range issues {
		keys[i.Number] = Key{Number: i.Number, Progress: progress[i.Number], Priority: ExplicitPriority(i)}
	}
	dependants(issues, selected, blockedBy, keys)
	return keys
}

// Deliberate duplication: WorkOrder in controlplane/order.go walks blockers the
// same way; see Key.
//
// dependants carries each open waiter's explicit priority to its reachable
// blockers. A waiter counts once per blocker, even through cycles or diamonds.
func dependants(issues []github.Issue, selected map[int]bool, blockedBy map[int][]int, keys map[int]Key) {
	for _, i := range issues {
		waiter, priority := i.Number, ExplicitPriority(i)
		if !selected[waiter] && priority == Unprioritised {
			continue
		}
		seen := map[int]bool{waiter: true}
		for stack := slices.Clone(blockedBy[waiter]); len(stack) > 0; {
			b := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[b] {
				continue
			}
			seen[b] = true
			k, open := keys[b]
			if !open {
				continue
			}
			if selected[waiter] {
				k.Unblocks++
			}
			k.Priority = max(k.Priority, priority)
			keys[b] = k
			stack = append(stack, blockedBy[b]...)
		}
	}
}
