package control

import (
	"slices"
	"sync"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type priority int

const (
	unprioritised priority = iota
	p3
	p2
	p1
	p0
)

var priorityOptions = [...]string{p0: issue.PriorityP0, p1: issue.PriorityP1, p2: issue.PriorityP2, p3: issue.PriorityP3}

func explicitPriority(i github.Issue) priority {
	if n := slices.Index(priorityOptions[:], i.FieldOption(issue.PriorityField)); n > 0 {
		return priority(n)
	}
	return unprioritised
}

// Deliberate duplication: controlplane/order.go (WorkOrder) ranks the same way
// with the release keys added. Joining them is worth it once kindling ranks
// through controlplane or the Scope controller replaces this scheduler.
//
// rankKey orders p0 ahead of other work. Within either group, started work
// goes first, then effective priority, selected dependants and issue age.
type rankKey struct {
	number   int
	started  bool // a pull request or a ledger entry exists
	priority priority
	unblocks int
}

func (a rankKey) before(b rankKey) bool {
	switch {
	case (a.priority == p0) != (b.priority == p0):
		return a.priority == p0
	case a.started != b.started:
		return a.started
	case a.priority != b.priority:
		return a.priority > b.priority
	case a.unblocks != b.unblocks:
		return a.unblocks > b.unblocks
	}
	return a.number < b.number
}

// rankKeys includes all open local issues, including holders whose issues are
// no longer selected. Only selected waiters contribute to the tie-break.
func rankKeys(issues []github.Issue, selected, started map[int]bool, blockedBy map[int][]int) map[int]rankKey {
	keys := make(map[int]rankKey, len(issues))
	for _, i := range issues {
		keys[i.Number] = rankKey{number: i.Number, started: started[i.Number], priority: explicitPriority(i)}
	}
	dependants(issues, selected, blockedBy, keys)
	return keys
}

// Deliberate duplication: WorkOrder in controlplane/order.go walks blockers the
// same way; see rankKey.
//
// dependants carries each open waiter's explicit priority to its reachable
// blockers. A waiter counts once per blocker, even through cycles or diamonds.
func dependants(issues []github.Issue, selected map[int]bool, blockedBy map[int][]int, keys map[int]rankKey) {
	for _, i := range issues {
		waiter, priority := i.Number, explicitPriority(i)
		if !selected[waiter] && priority == unprioritised {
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
				k.unblocks++
			}
			k.priority = max(k.priority, priority)
			keys[b] = k
			stack = append(stack, blockedBy[b]...)
		}
	}
}

// ranking is the order issues take slots in. The scheduler reads it while
// Kindling.mu may be held, so it has a lock of its own, under which it calls
// nothing. The zero value and nil rank by number alone.
type ranking struct {
	mu   sync.Mutex
	keys map[int]rankKey
}

func (r *ranking) of(n int) rankKey {
	if r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		if k, ok := r.keys[n]; ok {
			return k
		}
	}
	return rankKey{number: n}
}

// Before reports whether issue a ranks ahead of issue b.
func (r *ranking) Before(a, b int) bool { return r.of(a).before(r.of(b)) }

// Urgent reports whether issue n is effectively p0.
func (r *ranking) Urgent(n int) bool { return r.of(n).priority == p0 }

// next returns the ranking of a new resync. An issue seen started stays
// started, since the ledger that showed it is absent from the resync.
func (r *ranking) next(keys map[int]rankKey) *ranking {
	for n, k := range keys {
		if r.of(n).started {
			k.started = true
			keys[n] = k
		}
	}
	return &ranking{keys: keys}
}

func (r *ranking) markStarted(n int) {
	k := r.of(n)
	k.started = true
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.keys == nil {
		r.keys = map[int]rankKey{}
	}
	r.keys[n] = k
}

// markStarted holds mu so that a resync that replaces the ranking keeps the mark.
func (s *Kindling) markStarted(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ranks.markStarted(n)
}
