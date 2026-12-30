package control

import (
	"context"
	"io"
	"log/slog"
	"math/rand"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// slotOrder runs the contenders through a single slot and returns the order
// their jobs started in. The slot is held while every contender asks for it, so
// each waits, and then freed; contenders arrive in the given order, which the
// result must not depend on.
func slotOrder(t *testing.T, selected []github.Issue, started map[int]bool, blockedBy map[int][]int, arrival []int) []int {
	t.Helper()
	cfg := &config.Config{Slots: 1}
	s := New(cfg, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	picked := map[int]bool{}
	for _, i := range selected {
		picked[i.Number] = true
	}
	s.rankBy(rankKeys(selected, picked, started, blockedBy))

	const holder = 1000 // never a contender; it ranks last
	gate := make(chan struct{})
	var mu sync.Mutex
	var order []int
	done := map[int]bool{holder: true}
	jobFor := func(n int) func(context.Context, *attempt.Job) error {
		return func(context.Context, *attempt.Job) error {
			mu.Lock()
			defer mu.Unlock()
			order = append(order, n)
			done[n] = true
			return nil
		}
	}
	ask := func(n int, run func(context.Context, *attempt.Job) error) {
		o := observed{Snapshot: issue.Snapshot{Issue: github.Issue{Number: n}}}
		if err := s.start(context.Background(), o, action{kind: actImplement}, "implement", run); err != nil {
			t.Fatal(err)
		}
	}

	ask(holder, func(context.Context, *attempt.Job) error { <-gate; return nil })
	for _, n := range arrival {
		ask(n, jobFor(n))
	}
	close(gate)

	// The main loop: take the best queued issue, ask for its job and end the pass.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		mu.Lock()
		finished := len(order) == len(arrival)
		mu.Unlock()
		if finished {
			break
		}
		n, ok := s.sched.Next(ctx)
		if !ok {
			t.Fatalf("timed out; started %v of %v", order, arrival)
		}
		mu.Lock()
		skip := done[n]
		mu.Unlock()
		if !skip {
			ask(n, jobFor(n))
		}
		finishTestPass(s, n, !skip)
	}
	return order
}

func labelled(n int, labels ...string) github.Issue {
	i := github.Issue{Number: n}
	for _, l := range labels {
		i.Labels = append(i.Labels, github.Label{Name: l})
	}
	return i
}

// TestSlotGoesByRank fails an implementation that grants the slot in the order
// issues were requeued (the listing is newest first), that prefers the newest
// issue, that takes the waiting issues in map order, or that counts only direct
// dependants.
func TestSlotGoesByRank(t *testing.T) {
	tests := []struct {
		name      string
		selected  []github.Issue
		started   map[int]bool
		blockedBy map[int][]int
		ready     []int // issues that may take a slot
		want      []int
	}{
		{
			// Oldest-first alone would start 5 before 9.
			name:     "started work before new work",
			selected: []github.Issue{labelled(5), labelled(9), labelled(7)},
			started:  map[int]bool{9: true},
			ready:    []int{5, 9, 7},
			want:     []int{9, 5, 7},
		},
		{
			// The prioritised issues are the newest, and 9 has higher priority.
			name:     "priority before none, highest first",
			selected: []github.Issue{labelled(3), githubtest.Prioritised(labelled(8), "p2"), githubtest.Prioritised(labelled(9), "p1"), labelled(4)},
			ready:    []int{3, 8, 9, 4},
			want:     []int{9, 8, 3, 4},
		},
		{
			// 9 blocks 5 which blocks 6: two wait on it, one of them indirectly.
			// 4 blocks only 10, and is older. 2 and 3 block nothing.
			name:      "more dependants first, through other issues, then older",
			selected:  []github.Issue{labelled(2), labelled(3), labelled(4), labelled(9), labelled(5), labelled(6), labelled(10)},
			blockedBy: map[int][]int{5: {9}, 6: {5}, 10: {4}},
			ready:     []int{2, 3, 4, 9},
			want:      []int{9, 4, 2, 3},
		},
		{
			name:      "started outranks priority, which outranks dependants",
			selected:  []github.Issue{labelled(1), githubtest.Prioritised(labelled(2), "p1"), labelled(3), labelled(4)},
			started:   map[int]bool{3: true},
			blockedBy: map[int][]int{4: {1}},
			ready:     []int{1, 2, 3},
			want:      []int{3, 2, 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The same order from every arrival order, including the reverse
			// of the expected one, shows the choice does not follow arrival.
			rng := rand.New(rand.NewSource(1))
			arrivals := [][]int{slices.Clone(tt.ready), slices.Clone(tt.want)}
			slices.Reverse(arrivals[1])
			for range 10 {
				a := slices.Clone(tt.ready)
				rng.Shuffle(len(a), func(i, j int) { a[i], a[j] = a[j], a[i] })
				arrivals = append(arrivals, a)
			}
			for _, arrival := range arrivals {
				got := slotOrder(t, tt.selected, tt.started, tt.blockedBy, arrival)
				if !slices.Equal(got, tt.want) {
					t.Fatalf("arrival %v: started %v, want %v", arrival, got, tt.want)
				}
			}
		})
	}
}

// Reject reading priority labels when an issue has no priority field value.
func TestPriorityLabelsDoNotAffectRank(t *testing.T) {
	older := labelled(1)
	for _, ghIssue := range []github.Issue{
		labelled(2, "priority/p0"),
		labelled(3, "priority/p0", "priority/p1", "priority/p2"),
	} {
		if got := explicitPriority(ghIssue); got != unprioritised {
			t.Errorf("issue #%d has priority %v, want unprioritised", ghIssue.Number, got)
		}
		keys := rankKeys([]github.Issue{ghIssue, older}, nil, nil, nil)
		rank := keys[ghIssue.Number]
		if rank.priority != unprioritised || !keys[older.Number].before(rank) {
			t.Errorf("issue #%d ranks as %+v, want unprioritised after #%d", ghIssue.Number, rank, older.Number)
		}
	}
}

func TestDependants(t *testing.T) {
	var issues []github.Issue
	selected := map[int]bool{}
	for _, n := range []int{4, 5, 6, 9, 10, 11, 12} {
		issues = append(issues, labelled(n))
		selected[n] = true
	}
	keys := rankKeys(issues, selected, nil, map[int][]int{5: {9}, 6: {5}, 10: {4}, 11: {12}, 12: {11}})
	for n, want := range map[int]int{9: 2, 5: 1, 4: 1, 11: 1, 12: 1} {
		if got := keys[n].unblocks; got != want {
			t.Errorf("#%d has %d dependants, want %d", n, got, want)
		}
	}
}

// W waits on the parent P, so its sub-issue S1 is what W waits for and ranks
// ahead of S2, which nothing waits on. S1 is the newer issue, so only the link
// ranks it first.
func TestSubIssuesRankByWhatWaitsOnTheirParent(t *testing.T) {
	const parent, waiter, other, sub = 5, 6, 8, 9
	subIssue := labelled(sub)
	subIssue.Parent = parent
	selected := []github.Issue{labelled(parent), labelled(waiter), labelled(other), subIssue}
	blockedBy := map[int][]int{waiter: {parent}}

	isParentNumber := func(n int) bool { return n == parent }
	edges := withSubIssueEdges(blockedBy, selected, isParentNumber)
	keys := rankKeys(selected, map[int]bool{waiter: true}, nil, edges)

	if !keys[sub].before(keys[other]) {
		t.Errorf("sub-issue %+v does not rank before the unrelated %+v", keys[sub], keys[other])
	}
	if len(blockedBy[parent]) != 0 {
		t.Errorf("the input map gained edges: %v", blockedBy)
	}

	// An issue that is not a parent does not wait on its sub-issues, so
	// nothing ranks the sub-issue by what waits on it.
	if edges := withSubIssueEdges(blockedBy, selected, func(int) bool { return false }); len(edges[parent]) != 0 {
		t.Errorf("a non-parent gained edges %v", edges[parent])
	}
}
