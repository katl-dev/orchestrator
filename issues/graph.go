package issues

import (
	"cmp"
	"maps"
	"slices"
)

// Reaches reports whether target is from, or blocks it directly or through
// other issues, as blockers lists them. It reads each issue once, so a cycle
// that does not pass through target ends the walk.
//
// A link recording that from blocks target closes a cycle exactly when this is
// true.
func Reaches[K comparable](from, target K, blockers func(K) ([]K, error)) (bool, error) {
	seen := map[K]bool{from: true}
	for next := []K{from}; len(next) > 0; {
		k := next[len(next)-1]
		next = next[:len(next)-1]
		if k == target {
			return true, nil
		}
		found, err := blockers(k)
		if err != nil {
			return false, err
		}
		for _, b := range found {
			if !seen[b] {
				seen[b] = true
				next = append(next, b)
			}
		}
	}
	return false, nil
}

// ClosesCycle reports whether recording that blocker blocks waiting would
// close a cycle, a self-link included.
func ClosesCycle[K comparable](waiting, blocker K, blockers func(K) ([]K, error)) (bool, error) {
	return Reaches(blocker, waiting, blockers)
}

// InCycles returns, in the order of keys and each once, the keys that lie on a
// cycle of the graph blockers describes. A key is on a cycle when one of its
// blockers reaches it. Keys reached only through blockers are walked but not
// reported. The walk makes O(V·(V+E)) calls to blockers in the worst case.
func InCycles[K comparable](keys []K, blockers func(K) ([]K, error)) ([]K, error) {
	seen := make(map[K]bool, len(keys))
	var cyclic []K
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true

		direct, err := blockers(key)
		if err != nil {
			return nil, err
		}
		for _, blocker := range direct {
			closes, err := ClosesCycle(key, blocker, blockers)
			if err != nil {
				return nil, err
			}
			if closes {
				cyclic = append(cyclic, key)
				break
			}
		}
	}
	return cyclic, nil
}

// DeadEnd is a blocker the walk did not pass, with every root it holds up.
type DeadEnd[K cmp.Ordered] struct {
	Issue  K
	Holds  []K // roots it holds up, directly or through worked issues, ascending
	Direct []K // issues with an edge to it, ascending
}

// Cycle is a strongly connected component of two or more issues, or one issue
// that blocks itself.
type Cycle[K cmp.Ordered] struct {
	Members []K    `json:"members"` // ascending
	Edges   [][2]K `json:"edges"`   // internal {issue, blocker} pairs, sorted by issue then blocker
}

// LongestChain returns the longest chain of blockers, first work first and
// target last. Equally long branches favor the first blocker in the given
// order. If any cycle is reachable from target, it returns cycles instead.
func LongestChain[K cmp.Ordered](target K, blockers map[K][]K) ([]K, []Cycle[K]) {
	reachable := map[K][]K{}
	var collect func(K)
	collect = func(n K) {
		if _, seen := reachable[n]; seen {
			return
		}
		reachable[n] = blockers[n]
		for _, b := range blockers[n] {
			collect(b)
		}
	}
	collect(target)
	if cycles := dependencyCycles(reachable); len(cycles) > 0 {
		return nil, cycles
	}

	type step struct {
		length  int
		blocker K
	}
	best := make(map[K]step, len(reachable))
	var length func(K) int
	length = func(n K) int {
		if found, ok := best[n]; ok {
			return found.length
		}
		longest := step{length: 1}
		for _, b := range reachable[n] {
			if candidate := 1 + length(b); candidate > longest.length {
				longest = step{length: candidate, blocker: b}
			}
		}
		best[n] = longest
		return longest.length
	}
	chain := make([]K, length(target))
	n := target
	for i := len(chain) - 1; i >= 0; i-- {
		chain[i] = n
		n = best[n].blocker
	}
	return chain, nil
}

// Stalls holds the cycles and dead ends in a dependency graph.
type Stalls[K cmp.Ordered] struct {
	Cycles   []Cycle[K]   // sorted by first member
	DeadEnds []DeadEnd[K] // sorted by issue
}

// FindStalls finds cycles in blockers and walks from each root along blockers.
// A root is always expanded. A reached blocker is expanded only if it is worked.
func FindStalls[K cmp.Ordered](roots []K, blockers map[K][]K, worked map[K]bool) Stalls[K] {
	type dependants struct {
		holds  map[K]bool
		direct map[K]bool
	}
	ends := map[K]dependants{}
	for _, root := range roots {
		seen := map[K]bool{root: true}
		next := []K{root}
		for len(next) > 0 {
			n := next[len(next)-1]
			next = next[:len(next)-1]
			for _, b := range blockers[n] {
				if worked[b] {
					if !seen[b] {
						seen[b] = true
						next = append(next, b)
					}
					continue
				}
				d, ok := ends[b]
				if !ok {
					d = dependants{holds: map[K]bool{}, direct: map[K]bool{}}
					ends[b] = d
				}
				d.holds[root], d.direct[n] = true, true
			}
		}
	}

	out := Stalls[K]{Cycles: dependencyCycles(blockers)}
	for _, id := range slices.Sorted(maps.Keys(ends)) {
		d := ends[id]
		out.DeadEnds = append(out.DeadEnds, DeadEnd[K]{
			Issue:  id,
			Holds:  slices.Sorted(maps.Keys(d.holds)),
			Direct: slices.Sorted(maps.Keys(d.direct)),
		})
	}
	return out
}

// dependencyCycles uses Tarjan's algorithm. The stack holds visited nodes
// whose component has not been completed, and low is the earliest index a
// node can reach through its DFS subtree and an edge to a stacked node.
func dependencyCycles[K cmp.Ordered](blockers map[K][]K) []Cycle[K] {
	var cycles []Cycle[K]
	var stack []K
	index, low := map[K]int{}, map[K]int{}
	onStack := map[K]bool{}
	var visit func(K)
	visit = func(n K) {
		index[n] = len(index) + 1
		low[n] = index[n]
		stack = append(stack, n)
		onStack[n] = true
		for _, b := range blockers[n] {
			switch {
			case index[b] == 0:
				visit(b)
				low[n] = min(low[n], low[b])
			case onStack[b]:
				low[n] = min(low[n], index[b])
			}
		}
		if low[n] != index[n] {
			return
		}

		start := len(stack) - 1
		for stack[start] != n {
			start--
		}
		component := stack[start:]
		stack = stack[:start]
		for _, member := range component {
			delete(onStack, member)
		}
		if len(component) == 1 && !slices.Contains(blockers[n], n) {
			return
		}

		members := slices.Clone(component)
		slices.Sort(members)
		inComponent := make(map[K]bool, len(members))
		for _, member := range members {
			inComponent[member] = true
		}
		c := Cycle[K]{Members: members}
		for _, member := range members {
			internal := map[K]bool{}
			for _, b := range blockers[member] {
				if inComponent[b] {
					internal[b] = true
				}
			}
			for _, b := range slices.Sorted(maps.Keys(internal)) {
				c.Edges = append(c.Edges, [2]K{member, b})
			}
		}
		cycles = append(cycles, c)
	}
	for n := range blockers {
		if index[n] == 0 {
			visit(n)
		}
	}
	slices.SortFunc(cycles, func(a, b Cycle[K]) int { return cmp.Compare(a.Members[0], b.Members[0]) })
	return cycles
}
