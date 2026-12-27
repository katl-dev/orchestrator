package control

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestQueueKeepsItemsOnCancellation(t *testing.T) {
	q := newQueue(func(a, b int) bool { return a < b })
	for _, n := range []int{9, 8, 7} {
		q.add(n)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if n, ok := q.get(ctx); n != 0 || ok {
		t.Errorf("cancelled get handed out (%d, %v)", n, ok)
	}
	if got := q.len(); got != 3 {
		t.Errorf("queued issues = %d, want 3", got)
	}
}

// Better-ranked issues return on every poll and slot release. Reject handing
// out by rank alone, which starves the rest whenever those return faster than
// they are cleared, and arrival order, which ignores rank in a queue that
// keeps up.
func TestQueueKeepsRankWithoutStarvingTheRest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue(func(a, b int) bool { return a < b })
		start := time.Now()
		for _, n := range []int{9, 8, 2, 1} {
			q.add(n)
		}

		handedOut := map[int]time.Duration{}
		var order []int
		for time.Since(start) < 4*maxQueueWait {
			n, _ := q.get(context.Background())
			if _, seen := handedOut[n]; !seen {
				handedOut[n] = time.Since(start)
				order = append(order, n)
			}
			time.Sleep(10 * time.Second) // the reconcile
			q.done(n)
			if n < 8 {
				q.add(n)
			}
		}

		if len(order) != 4 {
			t.Fatalf("handed out only %v while better-ranked issues kept returning", order)
		}
		if order[0] != 1 || handedOut[8] < maxQueueWait || handedOut[8] > handedOut[9] {
			t.Errorf("handed out first at %v, want rank order until an issue is overdue and among overdue ones", handedOut)
		}
		if handedOut[9] > maxQueueWait+time.Minute {
			t.Errorf("#9 waited %v, want little more than %v", handedOut[9], maxQueueWait)
		}
	})
}

// A free slot is offered through prefer. Reject a prefer that only adds, which
// leaves the issue behind every better-ranked one; one that leaves a queued
// issue where it was; one that hands preferred issues out by arrival; and one
// whose preference outlives the hand-out, which would starve the rest.
func TestPreferredIssuesGoFirstOnceAndByRank(t *testing.T) {
	q := newQueue(func(a, b int) bool { return a < b })
	for _, n := range []int{1, 2, 8} {
		q.add(n)
	}
	q.prefer(9)
	q.prefer(8) // queued already
	q.prefer(8)

	var order []int
	for q.len() > 0 {
		n, _ := q.get(context.Background())
		order = append(order, n)
		q.done(n)
	}
	if want := []int{8, 9, 1, 2}; !slices.Equal(order, want) {
		t.Fatalf("handed out %v, want the preferred issues first and by rank: %v", order, want)
	}

	q.add(8)
	q.add(1)
	if n, _ := q.get(context.Background()); n != 1 {
		t.Errorf("handed out #%d ahead of #1 after its preference was used", n)
	}
}
