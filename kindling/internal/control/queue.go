package control

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"
)

// queue is a set of issue numbers handed out best first by before: adding a
// queued issue again does nothing. Better-ranked issues can return faster than
// they are cleared, so rank alone would starve the rest. An issue in unseen,
// until it has been handed out once, and one queued for maxQueueWait therefore
// go ahead of the others, best first among themselves.
type queue struct {
	mu      sync.Mutex
	items   []int
	current int               // dequeued issue until reconciliation finishes
	since   map[int]time.Time // when each queued issue was added
	unseen  map[int]bool
	ready   chan struct{}
	before  func(a, b int) bool
}

// maxQueueWait is how long rank alone can keep a queued issue waiting. It is
// well above a pass over the issues of one poll, so rank decides unless the
// queue is falling behind.
const maxQueueWait = 5 * time.Minute

func newQueue(before func(a, b int) bool) *queue {
	return &queue{since: map[int]time.Time{}, ready: make(chan struct{}, 1), before: before}
}

func (q *queue) add(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, queued := q.since[n]; queued {
		return
	}
	q.since[n] = time.Now()
	q.items = append(q.items, n)
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

// seeOnce puts each of the given issues ahead of all others until it has been
// handed out once.
func (q *queue) seeOnce(issues map[int]bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.unseen = maps.Clone(issues)
}

func (q *queue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

func (q *queue) any(match func(int) bool, includeCurrent bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return (includeCurrent && q.current != 0 && match(q.current)) || slices.ContainsFunc(q.items, match)
}

func (q *queue) done(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.current == n {
		q.current = 0
	}
}

func (q *queue) get(ctx context.Context) (int, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			now := time.Now()
			due := func(n int) bool { return q.unseen[n] || now.Sub(q.since[n]) >= maxQueueWait }
			best := 0
			for i := range q.items {
				a, b := q.items[i], q.items[best]
				if due(a) && !due(b) || due(a) == due(b) && q.before(a, b) {
					best = i
				}
			}
			n := q.items[best]
			q.items = slices.Delete(q.items, best, best+1)
			delete(q.since, n)
			delete(q.unseen, n)
			q.current = n
			q.mu.Unlock()
			return n, true
		}
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return 0, false
		case <-q.ready:
		}
	}
}
