package issues

import (
	"errors"
	"reflect"
	"slices"
	"testing"
)

func blockersOf(edges map[int][]int) func(int) ([]int, error) {
	return func(k int) ([]int, error) { return edges[k], nil }
}

// A chain is reached through its middle: an implementation that reads only the
// direct blockers misses c from a.
func TestReachesFollowsAChain(t *testing.T) {
	edges := map[int][]int{1: {2}, 2: {3}}
	for _, tt := range []struct {
		from, target int
		want         bool
	}{{1, 3, true}, {1, 1, true}, {3, 1, false}} {
		if got, err := Reaches(tt.from, tt.target, blockersOf(edges)); err != nil || got != tt.want {
			t.Errorf("Reaches(%d, %d) = %v, %v; want %v", tt.from, tt.target, got, err, tt.want)
		}
	}
}

// 2 and 3 block each other and neither is the target: an implementation that
// does not remember what it has seen never returns.
func TestReachesEndsOnACycleAwayFromTheTarget(t *testing.T) {
	edges := map[int][]int{1: {2}, 2: {3}, 3: {2}}
	if got, err := Reaches(1, 9, blockersOf(edges)); err != nil || got {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestReachesReturnsABlockersError(t *testing.T) {
	boom := errors.New("boom")
	_, err := Reaches(1, 3, func(k int) ([]int, error) {
		if k == 2 {
			return nil, boom
		}
		return []int{2}, nil
	})
	if !errors.Is(err, boom) {
		t.Errorf("err = %v", err)
	}
}

func TestClosesCycle(t *testing.T) {
	blockers := blockersOf(map[int][]int{1: {2}, 2: {3}})
	for _, tt := range []struct {
		waiting, blocker int
		want             bool
	}{{3, 1, true}, {2, 2, true}, {1, 4, false}, {4, 1, false}, {1, 2, false}} {
		if got, err := ClosesCycle(tt.waiting, tt.blocker, blockers); err != nil || got != tt.want {
			t.Errorf("ClosesCycle(%d, %d) = %v, %v; want %v", tt.waiting, tt.blocker, got, err, tt.want)
		}
	}
}

func TestInCycles(t *testing.T) {
	blockers := blockersOf(map[int][]int{1: {2}, 2: {3}, 3: {2}, 4: {4}, 5: {6}, 7: {1}})
	for _, tt := range []struct {
		keys []int
		want []int
	}{
		{keys: []int{1, 2, 3, 4, 5, 6, 7}, want: []int{2, 3, 4}},
		{keys: []int{3, 2, 3}, want: []int{3, 2}},
	} {
		if got, err := InCycles(tt.keys, blockers); err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("InCycles(%v) = %v, %v; want %v", tt.keys, got, err, tt.want)
		}
	}
}

func TestInCyclesReturnsABlockersError(t *testing.T) {
	boom := errors.New("boom")
	_, err := InCycles([]int{1}, func(k int) ([]int, error) {
		if k == 2 {
			return nil, boom
		}
		return []int{2}, nil
	})
	if !errors.Is(err, boom) {
		t.Errorf("InCycles error = %v, want %v", err, boom)
	}
}

// Reject a direct-only check, reporting nodes that only lead into a cycle,
// duplicate edges, and output whose order depends on map iteration.
func TestFindStallsCycles(t *testing.T) {
	edges := map[int][]int{
		2:  {3},
		3:  {5, 5},
		5:  {7},
		7:  {3, 9},
		9:  {9},
		11: {12},
		12: {13},
		13: {14},
		14: {15},
		15: {9},
	}
	want := []Cycle[int]{
		{Members: []int{3, 5, 7}, Edges: [][2]int{{3, 5}, {5, 7}, {7, 3}}},
		{Members: []int{9}, Edges: [][2]int{{9, 9}}},
	}
	for range 30 {
		if got := FindStalls(nil, edges, nil).Cycles; !reflect.DeepEqual(got, want) {
			t.Fatalf("cycles = %+v, want %+v", got, want)
		}
	}
}

// Reject stopping at a worked issue, following a dead end, or returning one
// record per waiting issue. Direct dependants differ from affected roots.
func TestFindStallsGroupsDeadEnds(t *testing.T) {
	edges := map[int][]int{30: {25, 13}, 25: {13, 13, 10}, 13: {9}}
	want := []DeadEnd[int]{
		{Issue: 10, Holds: []int{25, 30}, Direct: []int{25}},
		{Issue: 13, Holds: []int{25, 30}, Direct: []int{25, 30}},
	}
	got := FindStalls([]int{30, 25, 30}, edges, map[int]bool{25: true})
	if !reflect.DeepEqual(got.DeadEnds, want) {
		t.Errorf("dead ends = %+v, want %+v", got.DeadEnds, want)
	}
}

// Reject following the first blocker, listing all blockers, or resolving ties
// by something other than the given edge order.
func TestLongestChain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edges map[int][]int
		want  []int
	}{
		{"longest branch", map[int][]int{1: {2, 3, 4}, 2: {7}, 3: {5}, 5: {6}}, []int{6, 5, 3, 1}},
		{"equal branches", map[int][]int{1: {3, 2}, 3: {5, 4}, 2: {7}}, []int{5, 3, 1}},
		{"unreachable cycle", map[int][]int{1: {2}, 3: {4}, 4: {3}}, []int{2, 1}},
		{"target alone", nil, []int{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, cycles := LongestChain(1, tc.edges)
			if !slices.Equal(got, tc.want) || len(cycles) != 0 {
				t.Errorf("chain %v, cycles %v, want chain %v", got, cycles, tc.want)
			}
		})
	}
}

// Reject reporting a path when a short side branch cycles, and ignoring a
// self-link.
func TestLongestChainReportsReachableCycles(t *testing.T) {
	edges := map[int][]int{1: {2, 7, 9}, 2: {3}, 3: {4}, 4: {5}, 7: {8}, 8: {7}, 9: {9}}
	want := []Cycle[int]{
		{Members: []int{7, 8}, Edges: [][2]int{{7, 8}, {8, 7}}},
		{Members: []int{9}, Edges: [][2]int{{9, 9}}},
	}
	chain, cycles := LongestChain(1, edges)
	if len(chain) != 0 || !reflect.DeepEqual(cycles, want) {
		t.Errorf("chain %v, cycles %v, want cycles %v", chain, cycles, want)
	}
}

// An unmemoised walk would revisit each layer once for every route to it.
func TestLongestChainSharesWorkAcrossBranches(t *testing.T) {
	const layers = 40
	edges := map[int][]int{1: {2, 3}}
	for n := 2; n < 2*layers; n++ {
		next := 2 * (n/2 + 1)
		edges[n] = []int{next, next + 1}
	}
	want := []int{1}
	for n := 2; n <= 2*layers; n += 2 {
		want = append(want, n)
	}
	slices.Reverse(want)
	got, cycles := LongestChain(1, edges)
	if !slices.Equal(got, want) || len(cycles) != 0 {
		t.Errorf("chain %v, cycles %v, want chain %v", got, cycles, want)
	}
}
