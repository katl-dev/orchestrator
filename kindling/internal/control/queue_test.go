package control

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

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
