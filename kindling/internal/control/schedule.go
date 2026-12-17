package control

import (
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const (
	labelP0 = "priority/p0"
	labelP1 = "priority/p1"
	labelP2 = "priority/p2"

	priorityField = "Priority"
)

type priority int

const (
	unprioritised priority = iota
	p3
	p2
	p1
	p0
)

var priorityOptions = [...]string{p0: "p0", p1: "p1", p2: "p2", p3: "p3"}

func explicitPriority(i github.Issue) priority {
	if option := i.FieldOption(priorityField); option != "" {
		if n := slices.Index(priorityOptions[:], option); n >= 0 {
			return priority(n)
		}
		return unprioritised
	}
	switch {
	case i.HasLabel(labelP0):
		return p0
	case i.HasLabel(labelP1):
		return p1
	case i.HasLabel(labelP2):
		return p2
	default:
		return unprioritised
	}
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

func (s *Kindling) rank(n int) rankKey {
	s.rankMu.Lock()
	defer s.rankMu.Unlock()
	return s.rankLocked(n)
}

func (s *Kindling) rankLocked(n int) rankKey {
	if k, ok := s.ranks[n]; ok {
		return k
	}
	return rankKey{number: n}
}

// before reports whether issue a ranks ahead of issue b.
func (s *Kindling) before(a, b int) bool { return s.rank(a).before(s.rank(b)) }

// setRanksLocked replaces the ranking with a resync's. An issue seen started
// stays started, since the ledger that showed it is absent from the resync.
func (s *Kindling) setRanksLocked(keys map[int]rankKey) {
	s.rankMu.Lock()
	defer s.rankMu.Unlock()
	for n, k := range keys {
		if s.ranks[n].started {
			k.started = true
			keys[n] = k
		}
	}
	s.ranks = keys
}

func (s *Kindling) markStarted(n int) {
	s.rankMu.Lock()
	defer s.rankMu.Unlock()
	if s.ranks == nil {
		s.ranks = map[int]rankKey{}
	}
	k := s.rankLocked(n)
	k.started = true
	s.ranks[n] = k
}
