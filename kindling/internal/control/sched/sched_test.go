package sched

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// ranks orders the given issues first to last, ahead of all others, which
// follow by number. The first of them, as many as urgent says, may interrupt.
type ranks struct {
	order  []int
	urgent int
}

func (r ranks) place(n int) int {
	if i := slices.Index(r.order, n); i >= 0 {
		return i
	}
	return len(r.order) + 1 + n
}

func (r ranks) Before(a, b int) bool { return r.place(a) < r.place(b) }

func (r ranks) Urgent(n int) bool { return r.place(n) < r.urgent }

// Reject direct equality checks that miss a wrapped slot interruption.
func TestInterrupted(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"slot", ErrSlotInterrupted, true},
		{"wrapped slot", fmt.Errorf("launch: %w", ErrSlotInterrupted), true},
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		{"unrelated", errors.New("launch failed"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Interrupted(tc.err); got != tc.want {
				t.Errorf("Interrupted(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

// hold starts a job of n that takes a slot.
func hold(t *testing.T, s *Scheduler, n int) {
	t.Helper()
	if !s.Start(n, true) {
		t.Fatalf("#%d found no free slot", n)
	}
}

// ask is a pass over n that finds a job to start, and reports whether it did.
func ask(s *Scheduler, n int) bool {
	started := s.Start(n, true)
	s.Settle(n, JobSlot)
	s.Done(n)
	return started
}

// decline is a pass over n that finds no job.
func decline(s *Scheduler, n int) {
	s.Settle(n, NoSlot)
	s.Done(n)
}

func next(t *testing.T, s *Scheduler) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	n, ok := s.Next(ctx)
	if !ok {
		t.Fatal("the queue handed out no issue")
	}
	return n
}

func heldBy(s *Scheduler) []int {
	var held []int
	for n, st := range s.Snapshot().Slots {
		if st.Held {
			held = append(held, n)
		}
	}
	slices.Sort(held)
	return held
}

func wantHeld(t *testing.T, s *Scheduler, want ...int) {
	t.Helper()
	if got := heldBy(s); !slices.Equal(got, want) {
		t.Fatalf("slots held by %v, want %v", got, want)
	}
}

// claimer is a running job that takes a slot through WithSlot.
type claimer struct {
	finish chan struct{} // closed to end the work in the slot
	result chan error
	ran    bool // read after result
}

// end lets the work in the slot finish and waits for the job.
func (c *claimer) end(t *testing.T) {
	t.Helper()
	close(c.finish)
	if err := <-c.result; err != nil {
		t.Error(err)
	}
}

// claimSlot starts a slotless job of n and returns once it has claimed a slot. The
// caller runs in a synctest bubble.
func claimSlot(ctx context.Context, s *Scheduler, n int) *claimer {
	c := &claimer{finish: make(chan struct{}), result: make(chan error, 1)}
	s.Start(n, false)
	go func() {
		c.result <- s.WithSlot(ctx, n, func() error {
			c.ran = true
			<-c.finish
			return nil
		})
	}()
	synctest.Wait()
	return c
}

// A job that held its slot from the start, or never gave it back, fails the
// held counts; one that ran its attempt without waiting fails the blocked check.
func TestJobWaitsForSlotOnlyAroundItsAgentAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(Options{Slots: 1, Order: ranks{}})
		hold(t, s, 1)
		c := claimSlot(t.Context(), s, 2)
		if !s.Snapshot().Slots[2].Claims {
			t.Fatal("the job did not wait for the slot")
		}
		wantHeld(t, s, 1)

		s.End(1, false)
		synctest.Wait()
		wantHeld(t, s, 2)

		close(c.finish)
		if err := <-c.result; err != nil || !c.ran {
			t.Fatalf("the work in the slot: ran %t, err %v", c.ran, err)
		}
		wantHeld(t, s)
	})
}

// A freed slot taken by whichever of the queued issue and the waiting job comes
// first would let the new issue start ahead of work already under way, and a
// slot given by arrival order would pass the worse-ranked claim.
func TestWaitingJobTakesFreedSlotAheadOfQueuedIssueAndByRank(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(Options{Slots: 1, Order: ranks{order: []int{1, 2, 5, 7}}})
		hold(t, s, 7)
		worse, better := claimSlot(t.Context(), s, 5), claimSlot(t.Context(), s, 2)
		if ask(s, 1) {
			t.Fatal("#1 started with the only slot held")
		}

		s.End(7, false)
		synctest.Wait()
		wantHeld(t, s, 2)
		if ask(s, 1) {
			t.Error("a queued issue took the slot a waiting job was owed")
		}
		wantHeld(t, s, 2)

		close(better.finish)
		close(worse.finish)
		if err := errors.Join(<-better.result, <-worse.result); err != nil {
			t.Error(err)
		}
	})
}

// A waiter that kept waiting after the hard stop would hang the shutdown, and
// one that ran its attempt anyway would act after the stop. Reject also losing
// the slot when the stop comes together with the grant.
func TestHardStopUnblocksWaitingJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(Options{Slots: 1, Order: ranks{}})
		hold(t, s, 1)
		ctx, kill := context.WithCancel(t.Context())
		c := claimSlot(ctx, s, 2)

		kill()
		if err := <-c.result; !errors.Is(err, context.Canceled) || c.ran {
			t.Errorf("waiter returned %v and ran = %t, want context.Canceled without running", err, c.ran)
		}
		if s.Snapshot().Slots[2].Claims {
			t.Error("the stopped job still claims a slot")
		}
		wantHeld(t, s, 1)

		ctx, kill = context.WithCancel(t.Context())
		c = claimSlot(ctx, s, 3)
		s.End(1, false)
		kill()
		close(c.finish)
		if err := <-c.result; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		wantHeld(t, s)
	})
}

// A lower claim cannot take the freed slot while the ready p0 is between
// dequeue and admission. A claim must still proceed when p0 releases it.
func TestFreshP0TakesFreedSlotBeforeLowerClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(Options{Slots: 1, Order: ranks{order: []int{3}, urgent: 1}})
		hold(t, s, 1)
		c := claimSlot(t.Context(), s, 2)
		s.Add(3)
		if n := next(t, s); n != 3 {
			t.Fatalf("dequeued #%d, want the p0 #3", n)
		}

		s.End(1, false)
		synctest.Wait()
		wantHeld(t, s)
		if !ask(s, 3) {
			t.Fatal("the p0 did not take the slot kept for it")
		}
		s.End(3, false)
		synctest.Wait()
		wantHeld(t, s, 2)
		c.end(t)
	})
}

// Cancellation entitles one waiting p0 to one slot, even when it reconciles
// again before the cancelled child has finished exiting.
func TestOneP0RequestInterruptsOnlyOneHolder(t *testing.T) {
	s := New(Options{Slots: 2, Order: ranks{order: []int{3, 1, 2}, urgent: 1}})
	var interrupted []int
	for _, n := range []int{1, 2} {
		hold(t, s, n)
		if err := s.BeginTurn(t.Context(), n, func(cause error) {
			if !errors.Is(cause, ErrSlotInterrupted) {
				t.Errorf("#%d interrupted by %v", n, cause)
			}
			interrupted = append(interrupted, n)
		}); err != nil {
			t.Fatal(err)
		}
	}

	for range 3 {
		if s.Start(3, true) {
			t.Fatal("p0 took the slot before the interrupted holder released it")
		}
	}

	if !slices.Equal(interrupted, []int{2}) {
		t.Errorf("interrupted %v, want only the lower-ranked #2", interrupted)
	}
	wantHeld(t, s, 1, 2)
	s.EndTurn(2)
	wantHeld(t, s, 1)
	if !s.Start(3, true) {
		t.Error("p0 did not get the slot #2 gave up")
	}
}

// The queue falls behind when better-ranked issues return on every poll, and
// a freed slot must not wait for it to reach an issue that can use the slot.
// Reject requeuing the waiting issues by rank, which leaves the slot empty
// until one of them is overdue; offering the slot by arrival; and waking
// every waiting issue for a slot that one of them takes.
func TestFreedSlotIsOfferedToTheBestWaitingIssue(t *testing.T) {
	// 1 and 2 only wait on their pull requests. 8 is the better of the two
	// that wait for the slot and asks last. The holder ranks last.
	s := New(Options{Slots: 1, Order: ranks{order: []int{1, 2, 8, 7, 9}}})
	hold(t, s, 9)
	for _, n := range []int{7, 8} {
		if ask(s, n) {
			t.Fatalf("#%d started with the only slot held", n)
		}
	}
	s.Add(1) // as a poll does
	s.Add(2)

	s.End(9, false)

	if n := next(t, s); n != 8 {
		t.Fatalf("the queue handed out #%d after the slot freed, want the best waiting issue #8", n)
	}
	if !ask(s, 8) {
		t.Fatal("#8 did not take the slot it was offered")
	}
	if slices.Contains(s.Snapshot().Queued, 7) {
		t.Error("#7 was queued for a slot that #8 has taken")
	}
}

// Reject starting whichever issue is observed while a slot is free, which
// passes over a better-ranked issue known to want the slot, and leaving the
// passed-over issue to the queue's order afterwards, where it would wait for
// its turn beside a free slot.
func TestFreeSlotIsLeftToBetterRankedWaitingIssue(t *testing.T) {
	s := New(Options{Slots: 1, Order: ranks{}})
	hold(t, s, 9)
	if ask(s, 5) {
		t.Fatal("#5 started with the only slot held")
	}
	s.End(9, false)

	// 6 is observed before the queue hands out 5.
	if ask(s, 6) {
		t.Fatal("#6 took the slot ahead of better-ranked #5, which waits for it")
	}
	if n := next(t, s); n != 5 {
		t.Fatalf("the queue handed out #%d, want #5", n)
	}
	if !ask(s, 5) {
		t.Fatal("#5 did not take the slot left to it")
	}

	// 5 gives the slot back and has no further job: the slot is 6's, without
	// 6 having to wait for a poll or for its turn by age.
	s.End(5, true)
	for passes := 0; ; passes++ {
		if passes == 4 {
			t.Fatal("#6 was not given the slot that #5 left")
		}
		if n := next(t, s); n != 6 {
			decline(s, n)
		} else if ask(s, 6) {
			break
		}
	}
}

// Started work goes on to its next job in the slot it frees. Reject giving
// the slot to an issue that is observed between the job's end and the pass
// that finds its next step, dropping that place in a pass that did not get to
// the next step, and holding the slot for the finished issue once a pass has
// found no job for it.
func TestFinishedJobKeepsItsSlotUntilItsNextStepIsKnown(t *testing.T) {
	for _, nextJob := range []bool{true, false} {
		t.Run(fmt.Sprintf("next step is a job: %t", nextJob), func(t *testing.T) {
			s := New(Options{Slots: 1, Order: ranks{}})
			hold(t, s, 5)
			s.End(5, true)
			if ask(s, 6) {
				t.Fatal("#6 took the slot before #5's next step was known")
			}
			if n := next(t, s); n != 5 {
				t.Fatalf("the queue handed out #%d, want #5", n)
			}
			s.Add(5)
			s.Settle(5, Undecided)
			s.Done(5)
			if ask(s, 6) {
				t.Fatal("#6 took the slot after a pass that left #5's next step open")
			}
			if n := next(t, s); n != 5 {
				t.Fatalf("the queue handed out #%d, want #5 again", n)
			}

			if nextJob {
				if !ask(s, 5) {
					t.Fatal("#5 did not get its slot back")
				}
				wantHeld(t, s, 5)
				return
			}
			decline(s, 5)
			if n := next(t, s); n != 6 {
				t.Fatalf("the queue handed out #%d, want #6", n)
			}
			if !ask(s, 6) {
				t.Fatal("#6 did not take the slot #5 left")
			}
			wantHeld(t, s, 6)
		})
	}
}

// An offer is one pass. Reject offering a freed slot once, to the best waiting
// issue alone: when that issue no longer wants it, the slot would stay empty
// until the queue reached the next one.
func TestDeclinedOfferPassesToTheNextWaitingIssue(t *testing.T) {
	s := New(Options{Slots: 1, Order: ranks{}})
	hold(t, s, 9)
	for _, n := range []int{6, 5} {
		if ask(s, n) {
			t.Fatalf("#%d started with the only slot held", n)
		}
	}
	s.Add(1) // better-ranked, and not after the slot
	s.End(9, false)

	if n := next(t, s); n != 5 {
		t.Fatalf("the queue handed out #%d, want #5", n)
	}
	decline(s, 5)
	if n := next(t, s); n != 6 {
		t.Fatalf("the queue handed out #%d after #5 declined the slot, want #6", n)
	}
	if !ask(s, 6) {
		t.Error("#6 did not take the slot")
	}
}

// A draining kindling starts no job, so an issue offered a slot would stay
// waiting and be offered it again at the end of every pass. Reject offering
// while draining, which would keep the loop from ever running out of issues,
// and requeuing an issue whose job ends meanwhile.
func TestDrainOffersNoSlot(t *testing.T) {
	s := New(Options{Slots: 1, Order: ranks{}})
	hold(t, s, 9)
	if ask(s, 5) {
		t.Fatal("#5 started with the only slot held")
	}

	s.Drain(nil)
	s.End(9, true)
	s.Settle(5, JobSlot) // a pass that ends during the drain
	s.Done(5)

	if queued := s.Snapshot().Queued; len(queued) != 0 {
		t.Errorf("issues %v queued during a drain, want none", queued)
	}
	if n, ok := s.Next(t.Context()); ok {
		t.Errorf("handed out #%d during a drain", n)
	}
}

// Queued work holds no slot back during a drain, since it will not start.
// Reject granting a slot to a waiting job, interrupting a turn that already
// has its slot, or starting a child whose grant was saved just before drain.
func TestDrainCancelsClaimsAndRefusesLateLaunch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(Options{Slots: 1, Order: ranks{}})
		hold(t, s, 1)
		ctx := t.Context()
		if err := s.BeginTurn(ctx, 1, func(err error) {
			t.Errorf("drain interrupted a turn: %v", err)
		}); err != nil {
			t.Fatal(err)
		}
		c := claimSlot(ctx, s, 2)
		s.Drain(nil)
		s.EndTurn(1)
		s.End(1, false)
		if err := <-c.result; !errors.Is(err, context.Canceled) || c.ran {
			t.Errorf("claim ran = %t, error = %v, want cancellation", c.ran, err)
		}
		wantHeld(t, s)
		if err := s.Launch(ctx, func() error {
			t.Error("drain admitted a child")
			return nil
		}); !errors.Is(err, context.Canceled) {
			t.Errorf("launch returned %v, want cancellation", err)
		}
		if s.Start(3, false) {
			t.Error("drain admitted a new slotless job")
		}
	})
}

// Reject releasing a waiting job before its context identifies a drain.
func TestDrainCancelsWorkBeforeReleasingClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(Options{Slots: 1, Order: ranks{}})
		hold(t, s, 1)
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		c := claimSlot(ctx, s, 2)
		draining := errors.New("draining")
		closing := make(chan struct{})
		resume := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.Drain(func() {
				close(closing)
				<-resume
				cancel(draining)
			})
		}()
		<-closing
		synctest.Wait()
		select {
		case err := <-c.result:
			t.Errorf("claim returned %v before work was cancelled", err)
		default:
		}
		close(resume)
		<-done
		if !t.Failed() {
			if err := <-c.result; !errors.Is(err, context.Canceled) || c.ran || context.Cause(ctx) != draining {
				t.Errorf("claim ran = %t, error = %v, work cause = %v", c.ran, err, context.Cause(ctx))
			}
		}
	})
}

// One listing changes the order, the selection and who may wait. Reject
// arbitrating between those, which interrupts a job for an issue that the same
// listing takes out of the wait, or keeps a slot from a claim for a p0 that the
// same listing deselects.
func TestPublishAppliesAListingAsOne(t *testing.T) {
	t.Run("a new p0 that may not wait", func(t *testing.T) {
		s := New(Options{Slots: 1, Order: ranks{}})
		hold(t, s, 1)
		if err := s.BeginTurn(t.Context(), 1, func(cause error) { t.Errorf("interrupted by %v", cause) }); err != nil {
			t.Fatal(err)
		}
		if ask(s, 8) {
			t.Fatal("#8 started with the only slot held")
		}
		s.Publish(Listing{Order: ranks{order: []int{8}, urgent: 1}, Selected: map[int]bool{8: true}})
		if s.Snapshot().Slots[8].Waits {
			t.Error("#8 still waits for a slot")
		}
	})
	t.Run("a queued p0 that is deselected", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			urgent := ranks{order: []int{8}, urgent: 1}
			s := New(Options{Slots: 1, Order: urgent})
			s.Add(8)
			c := claimSlot(t.Context(), s, 2)
			wantHeld(t, s)
			s.Publish(Listing{Order: urgent, Selected: map[int]bool{2: true}})
			synctest.Wait()
			wantHeld(t, s, 2)
			c.end(t)
		})
	})
	t.Run("the queue follows the new order", func(t *testing.T) {
		s := New(Options{Order: ranks{}})
		s.Add(1)
		s.Publish(Listing{Order: ranks{order: []int{2, 1}}, Queue: []int{2, 3}, First: map[int]bool{3: true}})
		var order []int
		for range 3 {
			n := next(t, s)
			order = append(order, n)
			s.Done(n)
		}
		if want := []int{3, 2, 1}; !slices.Equal(order, want) {
			t.Errorf("handed out %v, want %v", order, want)
		}
	})
}

// A display shows whether a job waits for its slot. Reject missing either
// change, queuing them when nothing shows them, and queuing a job that is no
// issue's.
func TestClaimsQueueTheirIssue(t *testing.T) {
	for _, tc := range []struct {
		name   string
		show   bool
		n      int
		queued bool
	}{
		{"shown", true, 2, true},
		{"not shown", false, 2, false},
		{"no issue", true, -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := New(Options{Slots: 1, Order: ranks{}, QueueClaims: tc.show})
				hold(t, s, 1)
				c := claimSlot(t.Context(), s, tc.n)
				check := func(when string) {
					if got := slices.Contains(s.Snapshot().Queued, tc.n); got != tc.queued {
						t.Errorf("queued = %t %s, want %t", got, when, tc.queued)
					}
				}
				check("after the claim")
				if tc.queued {
					s.Done(next(t, s))
				}
				s.End(1, false)
				synctest.Wait()
				check("after the grant")
				c.end(t)
			})
		})
	}
}

// Reject any path that gives a slot out twice: a grant, a fresh start, a turn
// that takes its slot back and a changed limit all decide on the same count.
func TestNoSlotIsGivenTwice(t *testing.T) {
	const slots, issues, jobs = 3, 12, 40
	s := New(Options{Slots: slots, Order: ranks{order: []int{0, 1}, urgent: 2}})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var working, ended atomic.Int32
	work := func() {
		if n := working.Add(1); n > slots {
			t.Errorf("%d jobs work in %d slots", n, slots)
		}
		runtime.Gosched()
		working.Add(-1)
	}
	// The caller keeps its own record of who has a job, as kindling does, and
	// changes it together with the scheduler.
	var mu sync.Mutex
	hasJob := map[int]bool{}
	started := 0
	start := func(n int, slotted bool) (bool, Need) {
		mu.Lock()
		defer mu.Unlock()
		if started == jobs || hasJob[n] {
			return false, NoSlot
		}
		if !s.Start(n, slotted) {
			return false, JobSlot
		}
		started++
		hasJob[n] = true
		return true, NoSlot
	}
	end := func(n int) {
		mu.Lock()
		defer mu.Unlock()
		delete(hasJob, n)
		s.End(n, ended.Add(1) < jobs)
	}
	var running sync.WaitGroup
	run := func(n int, slotted bool) {
		defer end(n)
		turns := func() error {
			for range 3 {
				child, stop := context.WithCancelCause(ctx)
				if err := s.BeginTurn(ctx, n, stop); err != nil {
					return err
				}
				work()
				s.EndTurn(n)
				stop(child.Err())
			}
			return nil
		}
		var err error
		if slotted {
			err = turns()
		} else {
			err = s.WithSlot(ctx, n, turns)
		}
		if err != nil {
			t.Errorf("job of #%d: %v", n, err)
		}
	}
	for n := range issues {
		s.Add(n)
	}
	var loops sync.WaitGroup
	for range 4 {
		loops.Go(func() {
			for turn := 0; ended.Load() < jobs && ctx.Err() == nil; turn++ {
				step, stop := context.WithTimeout(ctx, 10*time.Millisecond)
				n, ok := s.Next(step)
				stop()
				if !ok {
					continue
				}
				slotted := turn%3 != 0
				admitted, need := start(n, slotted)
				if admitted {
					running.Go(func() { run(n, slotted) })
				}
				// Keep settling passes after the last admission so queued
				// urgent issues can release slots to the remaining claims.
				s.Settle(n, need)
				s.SetSlots(slots - turn%2) // lowered while jobs hold every slot
				s.Done(n)
			}
		})
	}
	loops.Wait()
	running.Wait()

	if ctx.Err() != nil {
		t.Fatalf("only %d of %d jobs ended", ended.Load(), jobs)
	}
	wantHeld(t, s)
}
