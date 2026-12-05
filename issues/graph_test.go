package issues

import (
	"reflect"
	"testing"
)

func TestStalls(t *testing.T) {
	for name, tt := range map[string]struct {
		graph  Graph
		roots  []int
		cycles []Cycle
		ends   []DeadEnd
	}{
		"a cycle with no direct back-edge": {
			graph:  Graph{Blockers: map[int][]int{3: {5}, 5: {7}, 7: {3}}, Worked: map[int]bool{3: true, 5: true, 7: true}},
			roots:  []int{3, 5, 7},
			cycles: []Cycle{{Members: []int{3, 5, 7}, Edges: [][2]int{{3, 5}, {5, 7}, {7, 3}}}},
		},
		"a dead end behind a worked issue": {
			graph: Graph{Blockers: map[int][]int{1: {2}, 2: {9}}, Worked: map[int]bool{1: true, 2: true}},
			roots: []int{1, 2},
			ends:  []DeadEnd{{Number: 9, Holds: []int{1, 2}, Direct: []int{2}}},
		},
		"the walk stops at a dead end": {
			graph: Graph{Blockers: map[int][]int{1: {2}, 2: {3}}, Worked: map[int]bool{1: true}},
			roots: []int{1},
			ends:  []DeadEnd{{Number: 2, Holds: []int{1}, Direct: []int{1}}},
		},
		"one dead end for the roots that share it, sorted": {
			graph: Graph{Blockers: map[int][]int{6: {9, 8}, 4: {9}}, Worked: map[int]bool{4: true, 6: true}},
			roots: []int{6, 4},
			ends:  []DeadEnd{{Number: 8, Holds: []int{6}, Direct: []int{6}}, {Number: 9, Holds: []int{4, 6}, Direct: []int{4, 6}}},
		},
		"cycles sorted, a self-blocker among them": {
			graph:  Graph{Blockers: map[int][]int{8: {9}, 9: {8}, 2: {2}}, Worked: map[int]bool{2: true, 8: true, 9: true}},
			roots:  []int{2, 8, 9},
			cycles: []Cycle{{Members: []int{2}, Edges: [][2]int{{2, 2}}}, {Members: []int{8, 9}, Edges: [][2]int{{8, 9}, {9, 8}}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cycles, ends := Stalls(tt.graph, tt.roots)
			if !reflect.DeepEqual(cycles, tt.cycles) || !reflect.DeepEqual(ends, tt.ends) {
				t.Errorf("cycles %+v, dead ends %+v", cycles, ends)
			}
		})
	}
}
