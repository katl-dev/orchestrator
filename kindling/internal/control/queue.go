package control

import (
	"context"
	"slices"
	"sync"
)

// queue is a set of issue numbers handed out best first by before: adding a
// queued issue again does nothing.
type queue struct {
	mu      sync.Mutex
	items   []int
	current int // dequeued issue until reconciliation finishes
	set     map[int]bool
	ready   chan struct{}
	before  func(a, b int) bool
}

func newQueue(before func(a, b int) bool) *queue {
	return &queue{set: map[int]bool{}, ready: make(chan struct{}, 1), before: before}
}

func (q *queue) add(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.set[n] {
		return
	}
	q.set[n] = true
	q.items = append(q.items, n)
	select {
	case q.ready <- struct{}{}:
	default:
	}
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
			best := 0
			for i := range q.items {
				if q.before(q.items[i], q.items[best]) {
					best = i
				}
			}
			n := q.items[best]
			q.items = slices.Delete(q.items, best, best+1)
			delete(q.set, n)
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
