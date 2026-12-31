// Package sched decides which of kindling's issues gets the next pass and which
// jobs hold its slots. It owns the queue and how long an issue can wait in it,
// who holds, waits for or gives up a slot, and what a drain, a switch or a new
// slot limit does to them. The caller reports facts: an issue needs a pass, a
// job asks to start or has ended, a poll has read the tracker.
//
// It leaves to the caller what a pass or a job does, how issues rank (Order),
// and whether an issue may have a job at all, which its selection, the cap on
// open pull requests and a drain decide.
//
// Each operation is atomic, and none calls the caller back except through
// Order, a turn's interrupt and the function given to WithSlot, which runs
// without the scheduler's lock. A caller can therefore hold a lock of its own
// over one operation to change its records in the same step. Next, WithSlot and
// BeginTurn wait, so they must be called without such a lock.
package sched

import (
	"context"
	"maps"
	"slices"
	"sync"
)

// Order ranks issues. The scheduler calls it while holding its own locks, so an
// implementation must not call the scheduler or wait for one of its callers.
type Order interface {
	// Before reports whether a goes ahead of b. It is a strict total order
	// that puts every urgent issue ahead of the others.
	Before(a, b int) bool
	// Urgent reports whether n may interrupt the job of an issue that is not
	// urgent.
	Urgent(n int) bool
}

// Options are fixed for the scheduler's life, except that Publish replaces
// Order and SetSlots replaces Slots.
type Options struct {
	Slots int
	Order Order
	// QueueClaims queues an issue when its running job claims a slot and again
	// when the job gets it, so that a pass can show the change. A job with a
	// number below 1 is no issue's and is never queued.
	QueueClaims bool
}

type Scheduler struct {
	queue       *queue
	queueClaims bool

	mu        sync.Mutex // acquired before the queue's lock
	order     Order
	slots     int
	draining  bool
	switching error        // why every new turn is refused, nil without a switch
	selected  map[int]bool // the last listing's, nil before the first
	running   map[int]bool // issues with a job
	waiting   map[int]bool // issues whose fresh job asked for a slot and waits
	returning map[int]bool // issues whose job has ended, until a pass settles their next step
	holders   map[int]*slotHolder
	held      int      // slots held by jobs, including those yielding to a lower limit
	claims    []*claim // running jobs waiting for a slot
}

func New(o Options) *Scheduler {
	return &Scheduler{
		queue:       newQueue(o.Order.Before),
		queueClaims: o.QueueClaims,
		order:       o.Order,
		slots:       o.Slots,
		running:     map[int]bool{},
		waiting:     map[int]bool{},
		returning:   map[int]bool{},
		holders:     map[int]*slotHolder{},
	}
}

// Listing is what a poll of the tracker found.
type Listing struct {
	Order    Order
	Selected map[int]bool // the issues to work on; others hold no slot back
	MayWait  map[int]bool // the issues that can still use a slot they wait for
	Queue    []int        // the issues that need a pass
	First    map[int]bool // the issues to hand out once ahead of all others
}

// Publish replaces what the last listing said. No slot is given or taken on
// the new order with the old selection or waiting issues.
func (s *Scheduler) Publish(l Listing) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order, s.selected = l.Order, maps.Clone(l.Selected)
	maps.DeleteFunc(s.waiting, func(n int, _ bool) bool { return !l.MayWait[n] })

	// Ranked before anything is queued, so the queue never orders by stale keys.
	s.queue.reorder(l.Order.Before)
	s.queue.seeOnce(l.First)
	for _, n := range l.Queue {
		s.queue.add(n)
	}
	s.grantLocked()
}

// SetSlots changes the limit. Jobs above a lower limit give up their slots at
// their next safe boundary.
func (s *Scheduler) SetSlots(limit int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.slots = limit
	s.grantLocked()
}

// Drain ends the hand-out of issues, and with it any claim of queued work on a
// slot. Running jobs still take slots to finish. A repeat changes nothing.
func (s *Scheduler) Drain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.draining = true
	s.queue.close()
	s.grantLocked()
}

// Switch interrupts every switchable turn and refuses each later one with
// reason. An interrupted job keeps its slot until it ends, so that it can save
// its state, and no turn is interrupted for a slot any more.
func (s *Scheduler) Switch(reason error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.switching = reason
	for _, h := range s.holders {
		if h.interrupt != nil && h.switchable {
			h.interrupt(ErrSwitchInterrupted)
		}
	}
}

// Add queues issue n for a pass. Adding a queued issue again does nothing.
func (s *Scheduler) Add(n int) { s.queue.add(n) }

// Next waits for an issue that needs a pass and returns the best one, or false
// once ctx ends or the scheduler drains. The issue is not handed out again
// before Done, even if it is queued meanwhile.
func (s *Scheduler) Next(ctx context.Context) (int, bool) { return s.queue.get(ctx) }

// Need is what a pass found its issue to need of the slots.
type Need int

const (
	NoSlot    Need = iota // the issue's next step takes no slot
	JobSlot               // the pass asked Start for a slot
	Undecided             // the pass ended before the next step was known and queued a repeat
)

// Settle records what a pass over issue n found, before Done ends the pass. A
// slot left to the issue goes to the next contender once the issue needs none.
// An undecided pass leaves the issue's place as it found it.
func (s *Scheduler) Settle(n int, need Need) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if need != Undecided {
		if need == NoSlot {
			delete(s.waiting, n)
		}
		delete(s.returning, n)
	}
	s.grantLocked()
}

// Done ends the pass that Next handed n out for.
func (s *Scheduler) Done(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue.done(n)
	s.grantLocked()
}

// Slot is what an issue or its job holds or wants of the slots.
type Slot struct {
	Waits  bool   // the issue waits for a slot to start a job
	Claims bool   // its running job waits for a slot to go on
	Held   bool   // its running job holds a slot
	Yields string // why the job must give up its slot, or gave up the one it claims again
}

// Snapshot is the scheduler's state at one moment.
type Snapshot struct {
	Queued  []int        // issues that need a pass
	Current []int        // issues handed out and not yet done
	Slots   map[int]Slot // issues and jobs that hold or want a slot
}

// Idle reports whether no issue is queued or in a pass.
func (s Snapshot) Idle() bool { return len(s.Queued) == 0 && len(s.Current) == 0 }

func (s *Scheduler) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	slots := make(map[int]Slot, len(s.holders)+len(s.waiting)+len(s.claims))
	for n, h := range s.holders {
		slots[n] = Slot{Held: h.held, Yields: h.yieldReason}
	}
	for n := range s.waiting {
		st := slots[n]
		st.Waits = true
		slots[n] = st
	}
	for _, c := range s.claims {
		if c.ctx.Err() == nil {
			st := slots[c.n]
			st.Claims = true
			slots[c.n] = st
		}
	}
	snap := Snapshot{Slots: slots}
	snap.Queued, snap.Current = s.queue.list()
	slices.Sort(snap.Queued)
	slices.Sort(snap.Current)
	return snap
}
