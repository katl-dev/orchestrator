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
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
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
	s.rankBy(backlog.Keys(selected, picked, started, blockedBy))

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
		o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: n}}}}
		if err := s.start(context.Background(), o, decide.Action{Kind: decide.ActImplement}, "implement", run); err != nil {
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
			selected: []github.Issue{githubtest.Labelled(5), githubtest.Labelled(9), githubtest.Labelled(7)},
			started:  map[int]bool{9: true},
			ready:    []int{5, 9, 7},
			want:     []int{9, 5, 7},
		},
		{
			// The prioritised issues are the newest, and 9 has higher priority.
			name:     "priority before none, highest first",
			selected: []github.Issue{githubtest.Labelled(3), githubtest.Prioritised(githubtest.Labelled(8), "p2"), githubtest.Prioritised(githubtest.Labelled(9), "p1"), githubtest.Labelled(4)},
			ready:    []int{3, 8, 9, 4},
			want:     []int{9, 8, 3, 4},
		},
		{
			// 9 blocks 5 which blocks 6: two wait on it, one of them indirectly.
			// 4 blocks only 10, and is older. 2 and 3 block nothing.
			name:      "more dependants first, through other issues, then older",
			selected:  []github.Issue{githubtest.Labelled(2), githubtest.Labelled(3), githubtest.Labelled(4), githubtest.Labelled(9), githubtest.Labelled(5), githubtest.Labelled(6), githubtest.Labelled(10)},
			blockedBy: map[int][]int{5: {9}, 6: {5}, 10: {4}},
			ready:     []int{2, 3, 4, 9},
			want:      []int{9, 4, 2, 3},
		},
		{
			name:      "started outranks priority, which outranks dependants",
			selected:  []github.Issue{githubtest.Labelled(1), githubtest.Prioritised(githubtest.Labelled(2), "p1"), githubtest.Labelled(3), githubtest.Labelled(4)},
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
