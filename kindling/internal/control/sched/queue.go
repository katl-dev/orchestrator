package sched

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"
)

// queue is a set of issue numbers handed out best first by before: adding a
// queued issue again does nothing. Better-ranked issues can return faster than
// they are cleared, so rank alone would starve the rest. An issue in first,
// until it has been handed out once, and one queued for maxQueueWait therefore
// go ahead of the others, best first among themselves.
type queue struct {
	mu      sync.Mutex
	closed  bool
	items   []int
	current map[int]bool      // dequeued issues until their passes finish
	since   map[int]time.Time // when each queued issue was added
	first   map[int]bool
	ready   chan struct{}
	before  func(a, b int) bool
}

// maxQueueWait is how long rank alone can keep a queued issue waiting. It is
// well above a pass over the issues of one poll, so rank decides unless the
// queue is falling behind.
const maxQueueWait = 5 * time.Minute

func newQueue(before func(a, b int) bool) *queue {
	return &queue{current: map[int]bool{}, since: map[int]time.Time{}, first: map[int]bool{}, ready: make(chan struct{}, 1), before: before}
}

func (q *queue) add(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.addLocked(n)
}

// prefer queues n ahead of the issues that add queued, also when n is queued
// already. It is for an issue that a free slot may be meant for: behind a
// queue that is falling behind, the slot would stay empty until the issue's
// turn came.
func (q *queue) prefer(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.first[n] = true
	q.addLocked(n)
}

func (q *queue) addLocked(n int) {
	if _, queued := q.since[n]; queued {
		return
	}
	q.since[n] = time.Now()
	q.items = append(q.items, n)
	q.signalReadyLocked()
}

func (q *queue) signalReadyLocked() {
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
	maps.Copy(q.first, issues)
}

// list returns the queued issues and those whose passes have not finished.
func (q *queue) list() (queued, current []int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.items), slices.Collect(maps.Keys(q.current))
}

// reorder replaces how issues rank, those already queued included.
func (q *queue) reorder(before func(a, b int) bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.before = before
}

// any reports whether match holds for an issue that is queued or in a pass.
func (q *queue) any(match func(int) bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for n := range q.current {
		if match(n) {
			return true
		}
	}
	return slices.ContainsFunc(q.items, match)
}

func (q *queue) done(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.current, n)
	if _, queued := q.since[n]; queued {
		q.signalReadyLocked()
	}
}

// close stops handing out issues and wakes a waiting get. Passes can still
// finish, and issues can still be queued, preferred and queried with their
// wait times and preferences intact.
func (q *queue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.signalReadyLocked()
}

func (q *queue) get(ctx context.Context) (int, bool) {
	for {
		q.mu.Lock()
		if q.closed || ctx.Err() != nil {
			q.mu.Unlock()
			return 0, false
		}
		now := time.Now()
		due := func(n int) bool { return q.first[n] || now.Sub(q.since[n]) >= maxQueueWait }
		best := -1
		for i, n := range q.items {
			if q.current[n] {
				continue
			}
			if best == -1 {
				best = i
				continue
			}
			b := q.items[best]
			if due(n) && !due(b) || due(n) == due(b) && q.before(n, b) {
				best = i
			}
		}
		if best != -1 {
			n := q.items[best]
			q.items = slices.Delete(q.items, best, best+1)
			delete(q.since, n)
			delete(q.first, n)
			q.current[n] = true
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
