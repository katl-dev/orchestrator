package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Reject direct equality checks that miss wrapped causes and classifications
// that omit either resumable interruption cause.
func TestInterruptedCause(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"slot", errSlotInterrupted, true},
		{"switch", errSwitchInterrupted, true},
		{"wrapped slot", fmt.Errorf("launch: %w", errSlotInterrupted), true},
		{"wrapped switch", fmt.Errorf("launch: %w", errSwitchInterrupted), true},
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		{"unrelated", errors.New("launch failed"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := interruptedCause(tc.err); got != tc.want {
				t.Errorf("interruptedCause(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

func slotFixture(slots int) *Kindling {
	return New(&config.Config{Slots: slots}, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// holdSlot starts an agent job on issue n that holds its slot until the returned
// function is called, and returns once it is running.
func holdSlot(t *testing.T, s *Kindling, n int) (finish func()) {
	t.Helper()
	gate, started := make(chan struct{}), make(chan struct{})
	o := observed{issue: github.Issue{Number: n}}
	err := s.start(context.Background(), o, action{kind: actImplement}, "implement", func(context.Context) error {
		close(started)
		<-gate
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	return func() { close(gate) }
}

func startSlotless(t *testing.T, ctx context.Context, s *Kindling, n int, run func(context.Context) error) {
	t.Helper()
	o := observed{issue: github.Issue{Number: n}}
	if err := s.startFree(ctx, o, action{kind: actRebase}, "rebase", run); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (s *Kindling) heldSlots() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held
}

func (s *Kindling) claimCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.claims)
}

// A rebase that took a slot for its git work would never start while agents hold
// every slot; and one that took no slot but did not run as a tracked job would
// not be in status or awaited by the drain.
func TestSlotlessJobRunsWithEverySlotHeldAndIsNotCounted(t *testing.T) {
	s := slotFixture(2)
	holdSlot(t, s, 1)
	holdSlot(t, s, 2)

	release, ran := make(chan struct{}), make(chan struct{})
	startSlotless(t, context.Background(), s, 3, func(context.Context) error {
		close(ran)
		<-release
		return nil
	})
	<-ran

	st := s.snapshot()
	if st.SlotsUsed != 2 {
		t.Errorf("slots used %d while a slotless job runs beside two agent jobs, want 2", st.SlotsUsed)
	}
	s.mu.Lock()
	tracked := s.running[3] != nil && s.running[3].Kind == "rebase"
	s.mu.Unlock()
	if !tracked {
		t.Error("the slotless job is not tracked in running")
	}

	close(release)
	eventually(t, "the slotless job to end", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.running[3] == nil })
}

// SlotsUsed that counted running jobs would report 1 here.
func TestSlotsUsedExcludesSlotlessJob(t *testing.T) {
	s := slotFixture(2)
	release, ran := make(chan struct{}), make(chan struct{})
	startSlotless(t, context.Background(), s, 1, func(context.Context) error {
		close(ran)
		<-release
		return nil
	})
	<-ran
	defer close(release)

	if got := s.snapshot().SlotsUsed; got != 0 {
		t.Errorf("slots used %d with only a slotless job running, want 0", got)
	}
}

// A job that held its slot from the start, or never gave it back, fails the
// held counts; one that ran its attempt without waiting fails the blocked check.
func TestJobWaitsForSlotOnlyAroundItsAgentAttempt(t *testing.T) {
	s := slotFixture(1)
	freeHolder := holdSlot(t, s, 1)

	attempt, inAttempt, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	startSlotless(t, context.Background(), s, 2, func(ctx context.Context) error {
		err := s.withSlot(ctx, 2, func() error {
			close(inAttempt)
			<-attempt
			return nil
		})
		done <- err
		return err
	})

	eventually(t, "the job to wait for a slot", func() bool { return s.claimCount() == 1 })
	select {
	case <-inAttempt:
		t.Fatal("the attempt ran with no free slot")
	default:
	}
	if got := s.heldSlots(); got != 1 {
		t.Errorf("held %d while the job waits, want only the holder's 1", got)
	}

	freeHolder()
	<-inAttempt
	if got := s.heldSlots(); got != 1 {
		t.Errorf("held %d during the attempt, want 1", got)
	}

	close(attempt)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	eventually(t, "the job's slot to be freed", func() bool { return s.heldSlots() == 0 })
}

// A freed slot taken by whichever of the queued issue and the waiting job comes
// first would let the new issue start ahead of work already under way, and a
// slot given by arrival order would pass the worse-ranked claim.
func TestWaitingJobTakesFreedSlotAheadOfQueuedIssueAndByRank(t *testing.T) {
	s := slotFixture(1)
	// Issue 2 outranks 5 and 7; 1 is the best of all but not started.
	s.setRanksLocked(map[int]rankKey{
		1: {number: 1, priority: p1},
		5: {number: 5, started: true},
		2: {number: 2, started: true},
		7: {number: 7},
	})
	freeHolder := holdSlot(t, s, 7)

	granted := make(chan int, 2)
	for i, n := range []int{5, 2} { // the worse one asks first
		startSlotless(t, context.Background(), s, n, func(ctx context.Context) error {
			return s.withSlot(ctx, n, func() error {
				granted <- n
				<-make(chan struct{}) // holds the slot until the test ends
				return nil
			})
		})
		eventually(t, "the claim", func() bool { return s.claimCount() == i+1 })
	}

	// A new issue asks while the slot is held: it must wait, not queue ahead.
	o := observed{issue: github.Issue{Number: 1}}
	if err := s.start(context.Background(), o, action{kind: actImplement}, "implement", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}

	freeHolder()
	if first := <-granted; first != 2 {
		t.Fatalf("slot went to %d, want the better-ranked claim 2", first)
	}
	// 1 asks again, as the queue would hand it out after the slot freed.
	if err := s.start(context.Background(), o, action{kind: actImplement}, "implement", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	startedNew := s.running[1] != nil
	s.mu.Unlock()
	if startedNew {
		t.Error("a queued issue took the slot a waiting job was owed")
	}
	if got := s.heldSlots(); got != 1 {
		t.Errorf("held %d, want the granted claim's 1", got)
	}
}

// A waiter that kept waiting after the hard stop would hang finish, and one that
// ran its attempt anyway would act after the stop.
func TestHardStopUnblocksWaitingJob(t *testing.T) {
	s := slotFixture(1)
	holdSlot(t, s, 1)

	ctx, kill := context.WithCancel(context.Background())
	ran := false
	result := make(chan error, 1)
	startSlotless(t, ctx, s, 2, func(ctx context.Context) error {
		err := s.withSlot(ctx, 2, func() error { ran = true; return nil })
		result <- err
		return err
	})
	eventually(t, "the job to wait", func() bool { return s.claimCount() == 1 })

	kill()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("waiter returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting job was not released by the hard stop")
	}
	if ran {
		t.Error("the attempt ran after the hard stop")
	}
	if s.claimCount() != 0 || s.heldSlots() != 1 {
		t.Errorf("claims %d held %d, want 0 and the holder's 1", s.claimCount(), s.heldSlots())
	}
}

// A lower claim cannot take the freed slot while the ready p0 is between
// dequeue and admission. A claim must still proceed when p0 releases it.
func TestFreshP0TakesFreedSlotBeforeLowerClaim(t *testing.T) {
	s := slotFixture(1)
	s.setRanksLocked(map[int]rankKey{3: {number: 3, priority: p0}})
	finishHolder := holdSlot(t, s, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ran := make(chan int, 2)
	startSlotless(t, ctx, s, 2, func(ctx context.Context) error {
		return s.withSlot(ctx, 2, func() error { ran <- 2; return nil })
	})
	eventually(t, "lower-priority claim", func() bool { return s.claimCount() == 1 })

	s.queue.add(3)
	n, ok := s.queue.get(ctx)
	if !ok || n != 3 {
		t.Fatalf("dequeued %d, %t, want p0 issue 3", n, ok)
	}
	finishHolder()
	eventually(t, "holder to release", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.running[1] == nil
	})
	o := observed{issue: github.Issue{Number: n}}
	reconciled := make(chan struct{})
	if err := s.start(ctx, o, action{kind: actImplement}, "implement", func(context.Context) error {
		ran <- 3
		// The fixture does not reconcile the issue again after the job ends.
		// Keep the job running until the queue clears the current reconciliation.
		<-reconciled
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.queue.done(n)
	close(reconciled)
	for _, want := range []int{3, 2} {
		select {
		case got := <-ran:
			if got != want {
				t.Fatalf("issue %d ran, want %d", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("issue %d did not run", want)
		}
	}
}

// Cancellation entitles one waiting p0 to one slot, even when it reconciles
// again before the cancelled child has finished exiting.
func TestOneP0RequestInterruptsOnlyOneHolder(t *testing.T) {
	s := slotFixture(2)
	s.setRanksLocked(map[int]rankKey{
		1: {number: 1, priority: p1},
		2: {number: 2, priority: p2},
		3: {number: 3, priority: p0},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := make(chan int, 2)
	cancelled := make(chan int, 2)
	finish := make(chan struct{})
	defer close(finish)
	for _, n := range []int{1, 2} {
		if err := s.start(ctx, observed{issue: github.Issue{Number: n}}, action{kind: actImplement}, "implement", func(ctx context.Context) error {
			_, stop := context.WithCancelCause(ctx)
			defer stop(nil)
			if err := s.beginTurn(ctx, n, func(cause error) {
				cancelled <- n
				stop(cause)
			}, false); err != nil {
				return err
			}
			started <- n
			<-finish
			s.endTurn(n)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("holder did not start")
		}
	}
	ran := make(chan struct{}, 1)
	for range 3 {
		if err := s.start(ctx, observed{issue: github.Issue{Number: 3}}, action{kind: actImplement}, "implement", func(context.Context) error {
			ran <- struct{}{}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case n := <-cancelled:
		if n != 2 {
			t.Fatalf("cancelled issue %d, want lower-ranked issue 2", n)
		}
	default:
		t.Fatal("p0 did not interrupt an occupied slot")
	}
	select {
	case n := <-cancelled:
		t.Errorf("also cancelled issue %d for the same p0 request", n)
	case <-ran:
		t.Error("p0 took the slot before the interrupted holder released it")
	default:
	}
	if got := s.heldSlots(); got != 2 {
		t.Errorf("held %d slots before the child exited, want 2", got)
	}
}

// The queue hands an overdue issue out ahead of better-ranked ones, and polls
// keep returning those that only wait. Reject yielding a free slot to every
// better-ranked queued issue, which leaves slots idle beside ready work, and
// yielding to none, which gives the slot to the worse of two that want it.
func TestFreeSlotYieldsOnlyToBetterQueuedWorkThatMayTakeIt(t *testing.T) {
	for _, tc := range []struct {
		last   actionKind
		starts bool
	}{
		{actWait, true},
		{actNone, true},
		{actImplement, false},
	} {
		t.Run(tc.last.String(), func(t *testing.T) {
			s := slotFixture(1)
			s.setRanksLocked(map[int]rankKey{1: {number: 1, started: true}, 2: {number: 2}})
			s.setStatus(observed{issue: github.Issue{Number: 1}}, action{kind: tc.last}, nil)
			s.queue.add(1)

			ran := make(chan struct{})
			err := s.start(context.Background(), observed{issue: github.Issue{Number: 2}}, action{kind: actPlan}, "plan", func(context.Context) error {
				close(ran)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			s.jobs.Wait()

			started := false
			select {
			case <-ran:
				started = true
			default:
			}
			if started != tc.starts {
				t.Errorf("started = %t with better-ranked #1 queued and last at %q, want %t", started, tc.last, tc.starts)
			}
			if !tc.starts && !s.queue.any(func(n int) bool { return n == 2 }, false) {
				t.Error("#2 yielded the slot and was not queued again")
			}
		})
	}
}
