package controlplane

import (
	"slices"
	"testing"
)

// Priorities in the fixtures: a higher value is more urgent, and p0 is the top.
const (
	p2   = 2
	p1   = 3
	p0   = 4
	none = 0
)

func oi(n, prio int, opts ...func(*OrderIssue)) OrderIssue {
	i := OrderIssue{Number: n, Priority: prio, Ready: true, Selected: true, Progress: NeedsPlan}
	for _, o := range opts {
		o(&i)
	}
	return i
}

func planned(i *OrderIssue)  { i.Progress = ReadyToImplement }
func inFlight(i *OrderIssue) { i.Progress = InFlight }
func onPath(i *OrderIssue)   { i.ReleasePath = true }
func notReady(i *OrderIssue) { i.Ready = false }

func TestWorkOrder(t *testing.T) {
	tests := []struct {
		name     string
		rejects  string
		in       OrderInput
		want     []int
		keys     []DecidingKey
		topSet   []int
		unblocks map[int]int
	}{
		{
			name:    "a ready finding before a top-priority issue",
			rejects: "no release-path key",
			in: OrderInput{
				Open: []OrderIssue{oi(1, p0), oi(2, p2, onPath)},
			},
			want:   []int{2, 1},
			keys:   []DecidingKey{"release path", ""},
			topSet: []int{1, 2},
		},
		{
			name:    "a finding waiting on a blocker puts the blocker on the release path",
			rejects: "propagating release-path status only from ready findings, which leaves the blocker behind top-priority work",
			in: OrderInput{
				// The finding waits, so only its blocker and the competitor are ready.
				Open:      []OrderIssue{oi(1, p0, planned), oi(2, p2, onPath, notReady), oi(3, none)},
				BlockedBy: map[int][]int{2: {3}},
			},
			want:   []int{3, 1},
			keys:   []DecidingKey{"release path", ""},
			topSet: []int{1, 3},
		},
		{
			name:    "blockers of a top-priority issue, through another, before planned work",
			rejects: "propagation to direct blockers only, or planning last across all priority bands",
			in: OrderInput{
				Open:      []OrderIssue{oi(1, p0), oi(2, none), oi(3, none), oi(4, p1, planned)},
				BlockedBy: map[int][]int{1: {2}, 2: {3}},
			},
			want:   []int{3, 2, 1, 4},
			keys:   []DecidingKey{"waiting work", "waiting work", "top priority", ""},
			topSet: []int{1, 2, 3},
		},
		{
			name:    "unplanned p0 before planned p1",
			rejects: "planning last across all priority bands",
			in:      OrderInput{Open: []OrderIssue{oi(1, p1, planned), oi(2, p0)}},
			want:    []int{2, 1},
			keys:    []DecidingKey{"top priority", ""},
			topSet:  []int{2},
		},
		{
			name:    "release path needing a plan before off-path in-flight p0",
			rejects: "ranking priority or progress ahead of the release path",
			in:      OrderInput{Open: []OrderIssue{oi(1, p0, inFlight), oi(2, none, onPath)}},
			want:    []int{2, 1},
			keys:    []DecidingKey{"release path", ""},
			topSet:  []int{1, 2},
		},
		{
			name:    "p0 progress bands before non-p0 in-flight work",
			rejects: "ranking progress ahead of the top priority",
			in:      OrderInput{Open: []OrderIssue{oi(1, p1, inFlight), oi(2, p0), oi(3, p0, planned), oi(4, p0, inFlight)}},
			want:    []int{4, 3, 2, 1},
			keys:    []DecidingKey{"needs a planner run", "needs a planner run", "top priority", ""},
			topSet:  []int{2, 3, 4},
		},
		{
			name:    "in flight before planned before planning",
			rejects: "an unstarted plan tying with an open pull request or ranking after planning",
			in: OrderInput{
				Open:      []OrderIssue{oi(5, p1), oi(7, p1, planned), oi(8, none, notReady), oi(9, none, inFlight)},
				BlockedBy: map[int][]int{8: {7}},
			},
			want: []int{9, 7, 5},
			keys: []DecidingKey{"needs a planner run", "needs a planner run", ""},
		},
		{
			name:    "a waiter that is not open counts for nothing",
			rejects: "counting a closed waiter as waiting work",
			in: OrderInput{
				Open:      []OrderIssue{oi(2, none), oi(3, none)},
				BlockedBy: map[int][]int{9: {3}},
			},
			want: []int{2, 3},
			keys: []DecidingKey{"number", ""},
		},
		{
			name:    "planned p2 before unplanned p1",
			rejects: "effective priority ahead of whether a planner run is needed within the same band",
			in:      OrderInput{Open: []OrderIssue{oi(1, p1), oi(2, p2, planned)}},
			want:    []int{2, 1},
			keys:    []DecidingKey{"needs a planner run", ""},
		},
		{
			name:    "p1 before a milestone p2, and milestone and plan before waiting work",
			rejects: "milestone ahead of priority, or the issue number or waiting work ahead of the milestone and plan",
			in: OrderInput{
				// Each later issue has more selected waiters, which are not ready
				// and so are not listed in the result.
				Open: []OrderIssue{
					oi(4, p2),
					oi(12, p2),
					oi(9, p2),
					oi(3, p2),
					oi(20, p1),
					oi(30, none, notReady),
					oi(31, none, notReady),
					oi(32, none, notReady),
					oi(33, none, notReady),
					oi(34, none, notReady),
					oi(35, none, notReady),
				},
				BlockedBy: map[int][]int{30: {3}, 31: {12}, 32: {12}, 33: {4}, 34: {4}, 35: {4}},
				Milestone: map[int]bool{12: true, 9: true, 3: true},
				Plan:      []int{9, 3},
			},
			// 12 is in the milestone but not the plan, so it follows 9 and 3.
			want: []int{20, 9, 3, 12, 4},
			keys: []DecidingKey{"priority", "release in work", "release in work", "release in work", ""},
		},
		{
			name:    "a diamond counts its waiter once",
			rejects: "counting a waiter once per path",
			in: OrderInput{
				// 50 is waited on by 51, 52 and, through both, 53: three waiters.
				// 40 has three direct waiters, so the two tie and 40 is older.
				Open: []OrderIssue{
					oi(40, p2),
					oi(50, p2),
					oi(51, p2),
					oi(52, p2),
					oi(53, p2),
					oi(60, p2),
					oi(61, p2),
					oi(62, p2),
				},
				BlockedBy: map[int][]int{51: {50}, 52: {50}, 53: {51, 52}, 60: {40}, 61: {40}, 62: {40}},
			},
			want:     []int{40, 50, 51, 52, 53, 60, 61, 62},
			keys:     []DecidingKey{"number", "waiting work", "number", "waiting work", "number", "number", "number", ""},
			unblocks: map[int]int{40: 3, 50: 3, 51: 1, 52: 1},
		},
		{
			name:    "an issue with no priority after any with one",
			rejects: "treating no priority as equal to the lowest",
			in:      OrderInput{Open: []OrderIssue{oi(1, none), oi(2, p2)}},
			want:    []int{2, 1},
			keys:    []DecidingKey{"priority", ""},
		},
		{
			name:    "no release: the issues.md rank",
			rejects: "any release key having an effect without a release",
			in: OrderInput{
				Open: []OrderIssue{
					oi(2, none),
					oi(3, none),
					oi(4, none),
					oi(5, none),
					oi(6, none),
					oi(7, none),
					oi(9, none),
					oi(10, none),
					oi(11, p0, notReady),
					oi(12, none, planned),
					oi(13, p2),
					oi(14, p1),
				},
				// 9 blocks 5 which blocks 6; 4 blocks 10; 7 blocks the top-priority 11.
				BlockedBy: map[int][]int{5: {9}, 6: {5}, 10: {4}, 11: {7}},
			},
			// Top group (7), planned (12), priority (14, 13), then waiters
			// (9: two, 4 and 5: one) and then issue number.
			want:   []int{7, 12, 14, 13, 9, 4, 5, 2, 3, 6, 10},
			keys:   []DecidingKey{"top priority", "needs a planner run", "priority", "priority", "waiting work", "number", "waiting work", "number", "number", "number", ""},
			topSet: []int{7},
		},
		{
			name:    "an issue that is not ready still raises its blocker",
			rejects: "filtering by readiness before propagating priority",
			in: OrderInput{
				Open:      []OrderIssue{oi(1, p0, notReady), oi(2, none), oi(3, p1)},
				BlockedBy: map[int][]int{1: {2}},
			},
			want:   []int{2, 3},
			keys:   []DecidingKey{"top priority", ""},
			topSet: []int{2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.in.TopPriority = p0
			got := WorkOrder(tt.in)
			var numbers, gotTop []int
			for i, r := range got {
				numbers = append(numbers, r.Number)
				if r.Place != int64(i+1) {
					t.Errorf("issue %d has place %d, want %d", r.Number, r.Place, i+1)
				}
				if tt.unblocks != nil && r.Unblocks != tt.unblocks[r.Number] {
					t.Errorf("issue %d unblocks %d, want %d", r.Number, r.Unblocks, tt.unblocks[r.Number])
				}
				if r.Top {
					gotTop = append(gotTop, r.Number)
				}
			}
			if !slices.Equal(numbers, tt.want) {
				t.Fatalf("order %v, want %v (rejects: %s)", numbers, tt.want, tt.rejects)
			}
			// Compare against the next entry and report the first difference,
			// even when a later key such as issue number also differs.
			for i, r := range got {
				if r.DecidedBy != tt.keys[i] {
					t.Errorf("issue %d decided by %q, want %q", r.Number, r.DecidedBy, tt.keys[i])
				}
			}
			slices.Sort(gotTop)
			if !slices.Equal(gotTop, tt.topSet) {
				t.Errorf("top %v, want %v", gotTop, tt.topSet)
			}
		})
	}
}

// Reject using only an issue's own priority, stopping at direct blockers,
// requiring readiness, or spreading the priority of a closed issue.
func TestEffectiveTop(t *testing.T) {
	for _, tc := range []struct {
		name    string
		waiters []OrderIssue
		want    bool
	}{
		{name: "transitive top", waiters: []OrderIssue{oi(3, p0, notReady)}, want: true},
		{name: "transitive lower", waiters: []OrderIssue{oi(3, p1, notReady)}},
		{name: "closed waiter"},
		{name: "release path", waiters: []OrderIssue{oi(3, none, onPath, notReady)}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := OrderInput{
				Open:        append([]OrderIssue{oi(1, none, notReady), oi(2, none, notReady)}, tc.waiters...),
				BlockedBy:   map[int][]int{2: {1}, 3: {2}},
				TopPriority: p0,
			}
			if got := EffectiveTop(in, 1); got != tc.want {
				t.Errorf("EffectiveTop for blocker = %t, want %t", got, tc.want)
			}
			if EffectiveTop(in, 4) {
				t.Error("absent issue was top")
			}
		})
	}
}
