package issues

import (
	"maps"
	"reflect"
	"slices"
	"testing"
)

// A direct check misses the ring, and enumerating simple cycles would split
// the branching component into two entries.
func TestAnalyzeCycles(t *testing.T) {
	graph := map[int][]int{
		3: {5}, 5: {7}, 7: {3},
		20: {22, 21, 21}, 21: {20}, 22: {20, 30}, 30: {30},
		40: {40},
	}
	roots := []int{30, 20, 3}
	want := []Cycle[int]{
		{Members: []int{3, 5, 7}, Edges: []Edge[int]{{3, 5}, {5, 7}, {7, 3}}},
		{Members: []int{20, 21, 22}, Edges: []Edge[int]{{20, 21}, {20, 22}, {21, 20}, {22, 20}}},
		{Members: []int{30}, Edges: []Edge[int]{{30, 30}}},
	}

	for range 2 {
		got, dead := Analyze(graph, roots, nil)
		if !reflect.DeepEqual(got, want) || len(dead) != 0 {
			t.Fatalf("cycles = %+v, dead ends = %+v, want %+v and no dead ends", got, dead, want)
		}
		slices.Reverse(roots)
		for _, blockers := range graph {
			slices.Reverse(blockers)
		}
	}
}

// The converging paths count each root once and preserve the immediate
// dependants. Nothing reachable solely through the terminal should appear.
func TestAnalyzeStopsAtDeadEnds(t *testing.T) {
	graph := map[int][]int{1: {2, 3}, 2: {4}, 3: {4}, 4: {5}, 5: {5}}
	roots := []int{2, 1, 1}
	dead := map[int]bool{4: true, 5: true}
	want := []DeadEnd[int]{{Issue: 4, DependantsOf: DependantsOf[int]{Roots: []int{1, 2}, Direct: []int{2, 3}}}}

	cycles, ends := Analyze(graph, roots, dead)
	if len(cycles) != 0 || !reflect.DeepEqual(ends, want) {
		t.Fatalf("cycles = %+v, dead ends = %+v, want no cycles and %+v", cycles, ends, want)
	}

	// If the terminal is also selected, its own blocker holds up that root
	// alone, even though other roots are waiting on the terminal.
	want = append(want, DeadEnd[int]{Issue: 5, DependantsOf: DependantsOf[int]{Roots: []int{4}, Direct: []int{4}}})
	_, ends = Analyze(graph, append(roots, 4), dead)
	if !reflect.DeepEqual(ends, want) {
		t.Errorf("dead ends with a terminal root = %+v, want %+v", ends, want)
	}
}

func TestDependants(t *testing.T) {
	graph := map[int][]int{5: {9}, 6: {5}, 10: {4}, 11: {12}, 12: {11}}
	got := map[int]int{}
	for id, d := range Dependants(graph, slices.Collect(maps.Keys(graph)), nil) {
		got[id] = len(d.Roots)
	}
	want := map[int]int{9: 2, 5: 1, 4: 1, 11: 1, 12: 1}
	if !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
