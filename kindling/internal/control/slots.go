package control

import (
	"context"
	"errors"
	"maps"
	"slices"
)

// A holder has no child to cancel during setup, checks and GitHub writes.
type slotHolder struct {
	held        bool
	cancel      context.CancelCauseFunc
	yielding    bool
	yieldReason string // retained while a paused holder waits to reclaim a slot
	switchable  bool
}

type claim struct {
	n       int
	ctx     context.Context
	granted chan struct{} // closed under mu when the slot is the job's
}

// withSlot gives an admitted job a slot around its agent work, including
// during a drain. A hard stop ends the wait.
func (s *Kindling) withSlot(ctx context.Context, n int, fn func() error) error {
	c := &claim{n: n, ctx: ctx, granted: make(chan struct{})}
	s.mu.Lock()
	s.claims = append(s.claims, c)
	if n > 0 && s.config().IssueStatus.Enabled() {
		s.queue.add(n)
	}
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

func (s *Kindling) waitClaim(c *claim) error {
	select {
	case <-c.granted:
	case <-c.ctx.Done():
	}
	if err := c.ctx.Err(); err != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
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

func (s *Kindling) holdLocked(n int) {
	h := s.holders[n]
	if h == nil {
		h = &slotHolder{}
		s.holders[n] = h
	}
	h.held = true
	h.yieldReason = ""
	s.held++
}

func (s *Kindling) releaseLocked(n int) {
	if h := s.holders[n]; h != nil {
		delete(s.holders, n)
		s.freeSlotLocked(h)
	}
}

// A paused holder stays attached to its job so the next turn claims a slot.
func (s *Kindling) freeSlotLocked(h *slotHolder) {
	if !h.held {
		return
	}
	h.held, h.yielding, h.cancel, h.switchable = false, false, nil, false
	s.held--
	s.grantLocked()
}

// beginTurn yields or reclaims a slot before the next child. Release and
// claim are ordered under mu so a continuation competes for the slot even
// when its release immediately triggers arbitration.
func (s *Kindling) beginTurn(ctx context.Context, n int, cancel context.CancelCauseFunc, switchable bool) error {
	s.mu.Lock()
	for h := s.holders[n]; !s.switching && h != nil; h = s.holders[n] {
		if h.held && !h.yielding {
			h.cancel, h.switchable = cancel, switchable
			break
		}
		c := &claim{n: n, ctx: ctx, granted: make(chan struct{})}
		s.claims = append(s.claims, c)
		if n > 0 && s.config().IssueStatus.Enabled() {
			s.queue.add(n)
		}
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
	switching := s.switching
	s.mu.Unlock()
	if switching {
		return errSwitching
	}
	return ctx.Err()
}

func (s *Kindling) endTurn(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h := s.holders[n]; h != nil {
		h.cancel, h.switchable = nil, false
		if h.yielding {
			s.freeSlotLocked(h)
		}
	}
}

func (s *Kindling) claimPrecedesLocked(n int) bool {
	rank := s.rank(n)
	return slices.ContainsFunc(s.claims, func(c *claim) bool {
		return c.ctx.Err() == nil && (rank.priority != p0 || s.before(c.n, n))
	})
}

// contendersLocked returns the issues a free slot may be meant for: those that
// asked for one and wait, and those whose job has just ended, whose next step
// usually needs one.
func (s *Kindling) contendersLocked() map[int]bool {
	contenders := maps.Clone(s.waiting)
	maps.Copy(contenders, s.returning)
	return contenders
}

// mayTakeSlotLocked reports whether a free slot is meant for n: no admitted
// claim precedes it, and fewer contenders rank ahead of it than slots are free.
func (s *Kindling) mayTakeSlotLocked(n int, contenders map[int]bool) bool {
	if s.claimPrecedesLocked(n) {
		return false
	}
	free := s.config().Slots - s.held
	for c := range contenders {
		if c != n && s.before(c, n) {
			free--
		}
	}
	return free > 0
}

// offerLocked has the queue hand out next the contenders that may take a free
// slot. Only the pass that observes an issue starts its job, so an offer is a
// pass: a contender that still wants the slot takes it, and one that does not
// stops contending when its pass ends, which offers the slot to the next.
func (s *Kindling) offerLocked() {
	if s.draining || s.switching {
		return
	}
	contenders := s.contendersLocked()
	for n := range contenders {
		if s.mayTakeSlotLocked(n, contenders) {
			s.queue.prefer(n)
		}
	}
}

// grantLocked arbitrates admitted claims and fresh work. A p0 that is queued
// or waits for a slot gets time to reconcile before a worse claim can take
// its slot. Only a p0 that has actually requested a slot can interrupt a
// holder. The queue's rank comparisons acquire rankMu, so the lock order is
// mu, queue, rankMu.
func (s *Kindling) grantLocked() {
	for s.held < s.config().Slots {
		best := -1
		for i, c := range s.claims {
			if c.ctx.Err() == nil && (best == -1 || s.before(c.n, s.claims[best].n)) {
				best = i
			}
		}
		if best == -1 {
			break
		}
		c := s.claims[best]
		p0Ahead := func(n int) bool {
			return s.running[n] == nil && (s.selected == nil || s.selected[n]) &&
				s.rank(n).priority == p0 && s.before(n, c.n)
		}
		if !s.draining && (s.queue.any(p0Ahead, true) || slices.ContainsFunc(slices.Collect(maps.Keys(s.waiting)), p0Ahead)) {
			break
		}
		s.claims = slices.Delete(s.claims, best, best+1)
		s.holdLocked(c.n)
		close(c.granted)
		if c.n > 0 && s.config().IssueStatus.Enabled() {
			s.queue.add(c.n)
		}
	}
	s.offerLocked()

	// Waiting jobs can collect a slot and stop at beginTurn. During a
	// switch they must never interrupt a running child to get that slot.
	if s.switching {
		return
	}
	p0Demand := 0
	if !s.draining {
		for n := range s.waiting {
			if s.rank(n).priority == p0 {
				p0Demand++
			}
		}
	}
	for _, c := range s.claims {
		if c.ctx.Err() == nil && s.rank(c.n).priority == p0 {
			p0Demand++
		}
	}
	needed := s.held - s.config().Slots + p0Demand
	for _, h := range s.holders {
		if h.yielding {
			needed--
		}
	}
	for ; needed > 0; needed-- {
		var victim *slotHolder
		var worst rankKey
		for n, h := range s.holders {
			rank := s.rank(n)
			if !h.held || h.yielding || rank.priority == p0 {
				continue
			}
			if victim == nil || (h.cancel != nil && victim.cancel == nil) ||
				((h.cancel == nil) == (victim.cancel == nil) && worst.before(rank)) {
				victim, worst = h, rank
			}
		}
		if victim == nil {
			break
		}
		victim.yielding = true
		victim.yieldReason = "yielding to a lower slot limit"
		if p0Demand > 0 {
			victim.yieldReason = "yielding to a p0"
		}
		if victim.cancel != nil {
			// Only the harness process group stops. The owning job releases
			// its slot at a safe boundary after the child has been reaped.
			victim.cancel(errSlotInterrupted)
		}
	}
}

// A switch leaves the slot with its job until the suspended checkpoint is saved.
func (s *Kindling) interruptForSwitchLocked() {
	for _, h := range s.holders {
		if h.cancel != nil && h.switchable {
			h.cancel(errSwitchInterrupted)
		}
	}
}

var (
	errSlotInterrupted   = errors.New("slot needed by a p0 issue")
	errSwitchInterrupted = errors.New("kindling is switching to a newer build mid-turn")
)

// interruptedCause alone classifies a cancel cause as a resumable interruption
// rather than a failure. Add new resumable interruption causes here.
func interruptedCause(err error) bool {
	return errors.Is(err, errSlotInterrupted) || errors.Is(err, errSwitchInterrupted)
}
