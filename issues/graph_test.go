package issues

import (
	"errors"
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
