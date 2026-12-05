package control

import (
	"math"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// rankKey orders ready issues for a slot. An issue ranks first when its work is
// started, then by the position of its best label in issues.priority_labels,
// then by how many selected issues wait on it, then by age.
type rankKey struct {
	number   int
	started  bool // a pull request or a ledger entry exists
	priority int  // index of the best matching priority label; MaxInt when none
	unblocks int  // selected issues that wait on this one, directly or not
}

func (a rankKey) before(b rankKey) bool {
	switch {
	case a.started != b.started:
		return a.started
	case a.priority != b.priority:
		return a.priority < b.priority
	case a.unblocks != b.unblocks:
		return a.unblocks > b.unblocks
	}
	return a.number < b.number
}

// rankKeys ranks the selected issues. blockedBy maps an issue to the numbers of
// the open issues blocking it.
func rankKeys(selected []github.Issue, started map[int]bool, blockedBy map[int][]int, priorityLabels []string) map[int]rankKey {
	unblocks := dependants(blockedBy)
	keys := make(map[int]rankKey, len(selected))
	for _, i := range selected {
		k := rankKey{number: i.Number, started: started[i.Number], priority: math.MaxInt, unblocks: unblocks[i.Number]}
		for p, l := range priorityLabels {
			if i.HasLabel(l) {
				k.priority = p
				break
			}
		}
		keys[i.Number] = k
	}
	return keys
}

// dependants counts, for each issue, the issues that wait on it directly or
// through other issues. blockedBy maps an issue to the issues blocking it.
func dependants(blockedBy map[int][]int) map[int]int {
	count := map[int]int{}
	for waiter := range blockedBy {
		seen := map[int]bool{waiter: true}
		for stack := slices.Clone(blockedBy[waiter]); len(stack) > 0; {
			b := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[b] {
				continue
			}
			seen[b] = true
			count[b]++
			stack = append(stack, blockedBy[b]...)
		}
	}
	return count
}

// rank returns an issue's key; an issue resync has not ranked sorts after every
// ranked one that is equal in the other terms, by age.
func (s *Kindling) rank(n int) rankKey {
	s.rankMu.Lock()
	defer s.rankMu.Unlock()
	return s.rankLocked(n)
}

func (s *Kindling) rankLocked(n int) rankKey {
	if k, ok := s.ranks[n]; ok {
		return k
	}
	return rankKey{number: n, priority: math.MaxInt}
}

// before reports whether issue a ranks ahead of issue b.
func (s *Kindling) before(a, b int) bool { return s.rank(a).before(s.rank(b)) }

// setRanks replaces the ranking with a resync's. An issue seen started stays
// started, because the pull request or ledger entry that showed it is not in
// the resync's data.
func (s *Kindling) setRanks(keys map[int]rankKey) {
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
