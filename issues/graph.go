package issues

import (
	"maps"
	"slices"
)

// Graph is the part of the dependency graph a caller read.
type Graph struct {
	// Blockers maps an issue to the open blockers that hold it. An issue that
	// is absent has no edges that were read.
	Blockers map[int][]int
	// Worked holds the issues the caller works, which resolve without anyone
	// else acting.
	Worked map[int]bool
}

// DeadEnd is a blocker the caller does not work, and what it holds up.
type DeadEnd struct {
	Number int
	Holds  []int // roots it holds up, directly or through worked issues, ascending
	Direct []int // issues in Holds with an edge to it, ascending
}

// Cycle is a set of issues that each wait on another of them.
type Cycle struct {
	Members []int    // ascending
	Edges   [][2]int // {issue, blocker} pairs among the members, sorted
}

// Stalls finds what keeps roots from progressing: the cycles of the graph, and
// the dead ends reached from each root through worked issues. A walk stops at a
// dead end. Both results are sorted by their lowest number.
func Stalls(g Graph, roots []int) ([]Cycle, []DeadEnd) {
	return cycles(g), deadEnds(g, roots)
}

func deadEnds(g Graph, roots []int) []DeadEnd {
	holds, direct := map[int]map[int]bool{}, map[int]map[int]bool{}
	for _, root := range roots {
		seen := map[int]bool{root: true}
		next := []int{root}
		for len(next) > 0 {
			n := next[len(next)-1]
			next = next[:len(next)-1]
			for _, b := range g.Blockers[n] {
				switch {
				case !g.Worked[b]:
					if holds[b] == nil {
						holds[b], direct[b] = map[int]bool{}, map[int]bool{}
					}
					holds[b][root] = true
					direct[b][n] = true
				case !seen[b]:
					seen[b] = true
					next = append(next, b)
				}
			}
		}
	}
	var found []DeadEnd
	for _, n := range slices.Sorted(maps.Keys(holds)) {
		found = append(found, DeadEnd{Number: n, Holds: slices.Sorted(maps.Keys(holds[n])), Direct: slices.Sorted(maps.Keys(direct[n]))})
	}
	return found
}

// cycles returns the strongly connected components of two or more issues, and
// each issue that blocks itself, by Tarjan's algorithm.
func cycles(g Graph) []Cycle {
	var (
		found   []Cycle
		stack   []int
		index   = map[int]int{}
		low     = map[int]int{}
		onStack = map[int]bool{}
		visit   func(n int)
	)
	visit = func(n int) {
		index[n] = len(index)
		low[n] = index[n]
		stack = append(stack, n)
		onStack[n] = true
		for _, b := range g.Blockers[n] {
			if _, seen := index[b]; !seen {
				visit(b)
				low[n] = min(low[n], low[b])
			} else if onStack[b] {
				low[n] = min(low[n], index[b])
			}
		}
		if low[n] != index[n] {
			return
		}
		at := slices.Index(stack, n)
		members := slices.Clone(stack[at:])
		stack = stack[:at]
		for _, m := range members {
			onStack[m] = false
		}
		if len(members) == 1 && !slices.Contains(g.Blockers[n], n) {
			return
		}
		slices.Sort(members)
		c := Cycle{Members: members}
		for _, m := range members {
			for _, b := range slices.Compact(slices.Sorted(slices.Values(g.Blockers[m]))) {
				if slices.Contains(members, b) {
					c.Edges = append(c.Edges, [2]int{m, b})
				}
			}
		}
		found = append(found, c)
	}
	for _, n := range slices.Sorted(maps.Keys(g.Blockers)) {
		if _, seen := index[n]; !seen {
			visit(n)
		}
	}
	slices.SortFunc(found, func(a, b Cycle) int { return a.Members[0] - b.Members[0] })
	return found
}
