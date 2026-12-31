package sched

import (
	"context"
	"errors"
	"maps"
	"slices"
)

// A holder has no child to interrupt during setup, checks and GitHub writes.
type slotHolder struct {
	held        bool
	interrupt   context.CancelCauseFunc
	yielding    bool
	yieldReason string // retained while a paused holder waits to reclaim a slot
}

type claim struct {
	n       int
	ctx     context.Context
	granted chan struct{} // closed under mu when the slot is the job's
}

// Start records that a job of issue n, which has none, starts, and reports
// whether it does. A job that needs a slot starts only when a free one is meant
// for it. Otherwise the issue waits: the queue hands it out next once a slot
// is, and its pass must ask again.
func (s *Scheduler) Start(n int, needsSlot bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining {
		return false
	}
	if needsSlot {
		// A free slot is left to the contenders that rank ahead of n. The queue
		// hands them out next, and n is offered the slot if they leave it.
		if !s.mayTakeSlotLocked(n, s.contendersLocked()) {
			s.waiting[n] = true
			s.grantLocked()
			return false
		}
		delete(s.waiting, n)
		s.holdLocked(n)
	}
	s.running[n] = true
	return true
}

// End records that the job of issue n has ended and frees the slot it holds.
// With again set the issue goes on to its next step, unless the scheduler
// drains. It is queued ahead, and until a pass settles that step it contends
// for a free slot, the one it frees included, so that ready work goes on to
// its next job unless a better-ranked issue waits.
func (s *Scheduler) End(n int, again bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.running, n)
	again = again && !s.draining
	if again {
		s.returning[n] = true
	}
	s.releaseLocked(n)
	if again {
		s.queue.prefer(n)
	}
}

// WithSlot calls fn while job n, started without a slot, holds one. It waits
// for the slot until ctx ends or the scheduler drains.
func (s *Scheduler) WithSlot(ctx context.Context, n int, fn func() error) error {
	s.mu.Lock()
	c := s.claimLocked(ctx, n)
	s.grantLocked()
	s.mu.Unlock()

	if err := s.waitClaim(c); err != nil {
		return err
	}
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.releaseLocked(n)
	}()
	return fn()
}

func (s *Scheduler) claimLocked(ctx context.Context, n int) *claim {
	c := &claim{n: n, ctx: ctx, granted: make(chan struct{})}
	s.claims = append(s.claims, c)
	s.queueClaimantLocked(n)
	return c
}

func (s *Scheduler) queueClaimantLocked(n int) {
	if s.queueClaims && n > 0 {
		s.queue.add(n)
	}
}

func (s *Scheduler) waitClaim(c *claim) error {
	select {
	case <-c.granted:
	case <-c.ctx.Done():
	case <-s.drained:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := c.ctx.Err()
	if s.draining && err == nil {
		err = context.Canceled
	}
	if err != nil {
		select {
		case <-c.granted:
			s.releaseLocked(c.n)
		default:
			s.claims = slices.DeleteFunc(s.claims, func(o *claim) bool { return o == c })
			s.grantLocked()
		}
		return err
	}
	return nil
}

func (s *Scheduler) holdLocked(n int) {
	h := s.holders[n]
	if h == nil {
		h = &slotHolder{}
		s.holders[n] = h
	}
	h.held = true
	h.yieldReason = ""
	s.held++
}

func (s *Scheduler) releaseLocked(n int) {
	if h := s.holders[n]; h != nil {
		delete(s.holders, n)
		s.freeSlotLocked(h)
	}
}

// A paused holder stays attached to its job so the next turn claims a slot.
func (s *Scheduler) freeSlotLocked(h *slotHolder) {
	if !h.held {
		return
	}
	h.held, h.yielding, h.interrupt = false, false, nil
	s.held--
	s.grantLocked()
}

// BeginTurn readies job n for its next child. A job that must give up its slot
// does so here and waits until it gets one again. The interrupt can stop the
// child when the slot is needed, until EndTurn clears it.
func (s *Scheduler) BeginTurn(ctx context.Context, n int, interrupt context.CancelCauseFunc) error {
	s.mu.Lock()
	for h := s.holders[n]; !s.draining && ctx.Err() == nil && h != nil; h = s.holders[n] {
		if h.held && !h.yielding {
			h.interrupt = interrupt
			break
		}
		// The claim precedes the release so a continuation competes for the
		// slot even when its release immediately triggers arbitration.
		c := s.claimLocked(ctx, n)
		if h.held {
			s.freeSlotLocked(h)
		} else {
			s.grantLocked()
		}
		s.mu.Unlock()
		if err := s.waitClaim(c); err != nil {
			return err
		}
		s.mu.Lock()
	}
	draining := s.draining
	s.mu.Unlock()
	if draining {
		return context.Canceled
	}
	return ctx.Err()
}

// Launch starts the child under the same lock that closes turn admission.
// A grant written during the drain does not make the child a running turn.
func (s *Scheduler) Launch(ctx context.Context, start func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return start()
}

// EndTurn records that the child of job n has been reaped. A job that must give
// up its slot loses it here.
func (s *Scheduler) EndTurn(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := s.holders[n]; h != nil {
		h.interrupt = nil
		if h.yielding {
			s.freeSlotLocked(h)
		}
	}
}

func (s *Scheduler) claimPrecedesLocked(n int) bool {
	urgent := s.order.Urgent(n)
	return slices.ContainsFunc(s.claims, func(c *claim) bool {
		return c.ctx.Err() == nil && (!urgent || s.order.Before(c.n, n))
	})
}

// contendersLocked returns the issues a free slot may be meant for: those that
// asked for one and wait, and those whose job has just ended, whose next step
// usually needs one.
func (s *Scheduler) contendersLocked() map[int]bool {
	contenders := maps.Clone(s.waiting)
	maps.Copy(contenders, s.returning)
	return contenders
}

// mayTakeSlotLocked reports whether a free slot is meant for n: no admitted
// claim precedes it, and fewer contenders rank ahead of it than slots are free.
func (s *Scheduler) mayTakeSlotLocked(n int, contenders map[int]bool) bool {
	if s.claimPrecedesLocked(n) {
		return false
	}
	free := s.slots - s.held
	for c := range contenders {
		if c != n && s.order.Before(c, n) {
			free--
		}
	}
	return free > 0
}

// offerLocked has the queue hand out next the contenders that may take a free
// slot. Only the pass that observes an issue starts its job, so an offer is a
// pass: a contender that still wants the slot takes it, and one that does not
// stops contending when its pass ends, which offers the slot to the next.
func (s *Scheduler) offerLocked() {
	contenders := s.contendersLocked()
	for n := range contenders {
		if s.mayTakeSlotLocked(n, contenders) {
			s.queue.prefer(n)
		}
	}
}

// grantLocked arbitrates admitted claims and fresh work. An urgent issue that
// is queued or waits for a slot gets time to reconcile before a worse claim can
// take its slot. Only an urgent issue that has actually requested a slot can
// interrupt a holder. The queue compares ranks under its own lock, so the lock
// order is mu, queue, Order.
func (s *Scheduler) grantLocked() {
	if s.draining {
		return
	}
	for s.held < s.slots {
		best := -1
		for i, c := range s.claims {
			if c.ctx.Err() == nil && (best == -1 || s.order.Before(c.n, s.claims[best].n)) {
				best = i
			}
		}
		if best == -1 {
			break
		}
		c := s.claims[best]
		urgentAhead := func(n int) bool {
			return !s.running[n] && (s.selected == nil || s.selected[n]) &&
				s.order.Urgent(n) && s.order.Before(n, c.n)
		}
		if s.queue.any(urgentAhead) || slices.ContainsFunc(slices.Collect(maps.Keys(s.waiting)), urgentAhead) {
			break
		}
		s.claims = slices.Delete(s.claims, best, best+1)
		s.holdLocked(c.n)
		close(c.granted)
		s.queueClaimantLocked(c.n)
	}
	s.offerLocked()

	urgentDemand := 0
	for n := range s.waiting {
		if s.order.Urgent(n) {
			urgentDemand++
		}
	}
	for _, c := range s.claims {
		if c.ctx.Err() == nil && s.order.Urgent(c.n) {
			urgentDemand++
		}
	}
	needed := s.held - s.slots + urgentDemand
	for _, h := range s.holders {
		if h.yielding {
			needed--
		}
	}
	for ; needed > 0; needed-- {
		var victim *slotHolder
		var worst int
		for n, h := range s.holders {
			if !h.held || h.yielding || s.order.Urgent(n) {
				continue
			}
			if victim == nil || (h.interrupt != nil && victim.interrupt == nil) ||
				((h.interrupt == nil) == (victim.interrupt == nil) && s.order.Before(worst, n)) {
				victim, worst = h, n
			}
		}
		if victim == nil {
			break
		}
		victim.yielding = true
		victim.yieldReason = "yielding to a lower slot limit"
		if urgentDemand > 0 {
			victim.yieldReason = "yielding to a p0"
		}
		if victim.interrupt != nil {
			// Only the harness process group stops. The owning job releases
			// its slot at a safe boundary after the child has been reaped.
			victim.interrupt(ErrSlotInterrupted)
		}
	}
}

// ErrSlotInterrupted is a resumable interruption for slot arbitration.
var ErrSlotInterrupted = errors.New("slot needed by a p0 issue")

func Interrupted(err error) bool { return errors.Is(err, ErrSlotInterrupted) }
