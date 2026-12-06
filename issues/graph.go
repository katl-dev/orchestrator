package issues

import (
	"cmp"
	"maps"
	"slices"
)

// Dependants returns the selected roots and immediate dependants that reach
// each blocker. Each list is sorted and contains each issue once. A terminal
// stops a walk that reaches it, but can still start a walk if it is a root.
func Dependants[ID cmp.Ordered](blockedBy map[ID][]ID, roots []ID, terminal map[ID]bool) map[ID]DependantsOf[ID] {
	result := map[ID]DependantsOf[ID]{}
	direct := map[ID]map[ID]bool{}
	for _, root := range slices.Compact(slices.Sorted(slices.Values(roots))) {
		seen := map[ID]bool{root: true}
		stack := []ID{root}
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, b := range blockedBy[n] {
				if b != n {
					if direct[b] == nil {
						direct[b] = map[ID]bool{}
					}
					direct[b][n] = true
				}
				if seen[b] {
					continue
				}
				seen[b] = true
				d := result[b]
				d.Roots = append(d.Roots, root)
				result[b] = d
				if !terminal[b] {
					stack = append(stack, b)
				}
			}
		}
	}
	for b, d := range result {
		d.Direct = slices.Sorted(maps.Keys(direct[b]))
		result[b] = d
	}
	return result
}

type DependantsOf[ID cmp.Ordered] struct {
	Roots  []ID
	Direct []ID
}

type Edge[ID cmp.Ordered] struct {
	Issue, Blocker ID
}

type Cycle[ID cmp.Ordered] struct {
	Members []ID
	Edges   []Edge[ID]
}

type DeadEnd[ID cmp.Ordered] struct {
	Issue ID
	DependantsOf[ID]
}

// Analyze returns cycles in the graph reachable from roots and the dead ends
// that hold up those roots. It sorts cycles by their lowest ID, edges by issue
// then blocker, and dead ends by issue.
func Analyze[ID cmp.Ordered](blockedBy map[ID][]ID, roots []ID, dead map[ID]bool) ([]Cycle[ID], []DeadEnd[ID]) {
	var ends []DeadEnd[ID]
	dependants := Dependants(blockedBy, roots, dead)
	for _, id := range slices.Sorted(maps.Keys(dependants)) {
		if dead[id] {
			ends = append(ends, DeadEnd[ID]{Issue: id, DependantsOf: dependants[id]})
		}
	}

	// Tarjan's traversal tracks the earliest active node reachable from
	// each issue. When that node is the issue itself, the stack suffix
	// starting there is one strongly connected component.
	index := map[ID]int{}
	low := map[ID]int{}
	active := map[ID]bool{}
	var stack []ID
	var cycles []Cycle[ID]
	var visit func(ID)
	visit = func(n ID) {
		index[n] = len(index) + 1
		low[n] = index[n]
		active[n] = true
		stack = append(stack, n)
		for _, b := range blockedBy[n] {
			if dead[b] {
				continue
			}
			if index[b] == 0 {
				visit(b)
				low[n] = min(low[n], low[b])
			} else if active[b] {
				low[n] = min(low[n], index[b])
			}
		}
		if low[n] != index[n] {
			return
		}

		var members []ID
		for {
			m := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			members = append(members, m)
			delete(active, m)
			if m == n {
				break
			}
		}
		if len(members) == 1 && (dead[n] || !slices.Contains(blockedBy[n], n)) {
			return
		}

		slices.Sort(members)
		cycle := Cycle[ID]{Members: members}
		for _, m := range members {
			for _, b := range slices.Compact(slices.Sorted(slices.Values(blockedBy[m]))) {
				if _, internal := slices.BinarySearch(members, b); internal {
					cycle.Edges = append(cycle.Edges, Edge[ID]{Issue: m, Blocker: b})
				}
			}
		}
		cycles = append(cycles, cycle)
	}
	for _, root := range roots {
		if index[root] == 0 {
			visit(root)
		}
	}
	slices.SortFunc(cycles, func(a, b Cycle[ID]) int { return cmp.Compare(a.Members[0], b.Members[0]) })
	return cycles, ends
}
