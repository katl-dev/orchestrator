package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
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
	err := s.start(context.Background(), o, action{kind: actImplement}, "implement", func(context.Context, *job) error {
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

func startSlotless(t *testing.T, ctx context.Context, s *Kindling, n int, run func(context.Context, *job) error) {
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
	startSlotless(t, context.Background(), s, 3, func(context.Context, *job) error {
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
	startSlotless(t, context.Background(), s, 1, func(context.Context, *job) error {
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

// Reject building slot rows from running jobs or issue status, omitting the
// window review, and listing a waiting job in the slot table.
func TestSnapshotSeparatesSlotsAndSlotlessJobs(t *testing.T) {
	s := slotFixture(4)
	start := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	last := start.Add(-time.Minute)
	s.setRanksLocked(map[int]rankKey{1: {number: 1, priority: p0}})
	s.queue.add(1)
	s.mu.Lock()
	s.running[7] = &job{Kind: "implement", Started: start}
	s.running[9] = &job{Kind: "implement", Started: start}
	s.running[12] = &job{Kind: "rebase", Started: start, step: "rebasing"}
	s.window = &job{Kind: "window-review", Started: start}
	s.holdLocked(9)
	s.holdLocked(windowJob)
	s.holdLocked(7)
	s.claims = append(s.claims, &claim{n: 12, ctx: t.Context(), granted: make(chan struct{})})
	s.grantLocked()
	s.mu.Unlock()

	s.running[7].noteAttempt(&Attempt{Role: config.RoleImplementer, Profile: "one/a/low", Started: start})
	s.window.noteAttempt(&Attempt{Role: config.RoleArchitecture, Profile: "two/c/low", Started: start})
	defer s.running[9].showStep("running checks")()
	s.setStatus(observed{issue: github.Issue{Number: 7}, ledger: Ledger{Attempts: []Attempt{
		{Role: config.RolePlanner, Outcome: "done", Started: last, Cost: 1.5},
	}}}, action{kind: actImplement})

	st := s.snapshot()
	wantSlots := []SlotState{
		{State: "held", Job: &JobState{Number: 7, Kind: "implement", Activity: "implementer (one/a/low)", Role: config.RoleImplementer, Profile: "one/a/low", Started: start, Spend: 1.5, Last: "planner done", LastAt: last}},
		{State: "held", Job: &JobState{Number: 9, Kind: "implement", Activity: "running checks", Started: start}},
		{State: "held", Job: &JobState{Kind: "window-review", Activity: config.RoleArchitecture + " (two/c/low)", Role: config.RoleArchitecture, Profile: "two/c/low", Started: start}},
		{State: "free"},
	}
	wantSlotless := []JobState{{Number: 12, Kind: "rebase", Activity: "waiting for a slot", Started: start}}
	if st.Slots != 4 || st.SlotsUsed != 3 || !reflect.DeepEqual(st.SlotRows, wantSlots) || !reflect.DeepEqual(st.SlotlessJobs, wantSlotless) {
		t.Fatalf("status of %d/%d slots: rows %+v, jobs without a slot %+v", st.SlotsUsed, st.Slots, st.SlotRows, st.SlotlessJobs)
	}
}

// A paused holder keeps its yield reason when it claims another slot. Reducing
// capacity keeps occupied rows visible and does not report p0 demand.
func TestSnapshotReportsSlotYieldReasons(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
	}{
		{"p0", "yielding to a p0"},
		{"reload", "yielding to a lower slot limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := slotFixture(2)
			s.setRanksLocked(map[int]rankKey{
				1: {number: 1, priority: p1},
				2: {number: 2, priority: p2},
				3: {number: 3, priority: p0},
			})
			s.mu.Lock()
			s.running[1] = &job{Kind: "implement"}
			s.running[2] = &job{Kind: "implement"}
			s.holdLocked(1)
			s.holdLocked(2)
			s.mu.Unlock()

			child, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			if err := s.beginTurn(child, 2, stop, false); err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			if tc.name == "reload" {
				cfg := *s.config()
				cfg.Slots = 1
				s.cfg.Store(&cfg)
			} else {
				s.running[3] = &job{Kind: "implement"}
				s.claims = append(s.claims, &claim{n: 3, ctx: t.Context(), granted: make(chan struct{})})
			}
			s.grantLocked()
			s.mu.Unlock()
			if !errors.Is(context.Cause(child), errSlotInterrupted) {
				t.Fatal("yield did not interrupt the turn")
			}
			st := s.snapshot()
			if len(st.SlotRows) != 2 || st.SlotRows[1].State != tc.reason || st.SlotRows[1].Job == nil ||
				st.SlotRows[1].Job.Number != 2 || st.SlotRows[1].Job.Activity != "preparing the job" {
				t.Fatalf("before the yield, got slot rows %+v", st.SlotRows)
			}

			s.endTurn(2)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- s.beginTurn(ctx, 2, nil, false) }()
			defer func() {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Errorf("canceling the paused job's slot claim returned %v, want context.Canceled", err)
				}
			}()
			eventually(t, "the paused job to claim a slot", func() bool { return s.claimCount() == 1 })
			st = s.snapshot()
			want := []JobState{{Number: 2, Kind: "implement", Activity: "waiting for a slot after " + tc.reason}}
			if len(st.SlotRows) != st.Slots || !reflect.DeepEqual(st.SlotlessJobs, want) {
				t.Fatalf("after the yield, got slot rows %+v and jobs without a slot %+v", st.SlotRows, st.SlotlessJobs)
			}
		})
	}
}

// A job that held its slot from the start, or never gave it back, fails the
// held counts; one that ran its attempt without waiting fails the blocked check.
func TestJobWaitsForSlotOnlyAroundItsAgentAttempt(t *testing.T) {
	s := slotFixture(1)
	freeHolder := holdSlot(t, s, 1)

	attempt, inAttempt, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	startSlotless(t, context.Background(), s, 2, func(ctx context.Context, j *job) error {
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
		startSlotless(t, context.Background(), s, n, func(ctx context.Context, j *job) error {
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
	if err := s.start(context.Background(), o, action{kind: actImplement}, "implement", func(context.Context, *job) error { return nil }); err != nil {
		t.Fatal(err)
	}

	freeHolder()
	if first := <-granted; first != 2 {
		t.Fatalf("slot went to %d, want the better-ranked claim 2", first)
	}
	// 1 asks again, as the queue would hand it out after the slot freed.
	if err := s.start(context.Background(), o, action{kind: actImplement}, "implement", func(context.Context, *job) error { return nil }); err != nil {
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
	startSlotless(t, ctx, s, 2, func(ctx context.Context, j *job) error {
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
	startSlotless(t, ctx, s, 2, func(ctx context.Context, j *job) error {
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
	if err := s.start(ctx, o, action{kind: actImplement}, "implement", func(context.Context, *job) error {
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
		if err := s.start(ctx, observed{issue: github.Issue{Number: n}}, action{kind: actImplement}, "implement", func(ctx context.Context, j *job) error {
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
		if err := s.start(ctx, observed{issue: github.Issue{Number: 3}}, action{kind: actImplement}, "implement", func(context.Context, *job) error {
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

// ask stands in for a pass over issue n that finds a job to start: it asks for
// a slot and ends the pass. It reports whether the job started; the job holds
// its slot until finish is closed.
func ask(t *testing.T, s *Kindling, n int, finish <-chan struct{}) bool {
	t.Helper()
	o := observed{issue: github.Issue{Number: n}}
	err := s.start(context.Background(), o, action{kind: actPlan}, "plan", func(context.Context, *job) error {
		<-finish
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	finishTestPass(s, n, true)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running[n] != nil
}

func finishTestPass(s *Kindling, n int, requestedSlot bool) {
	s.queue.done(n)
	s.endPass(n, requestedSlot, false)
}

// handedOut returns the issue the queue hands out next.
func handedOut(t *testing.T, s *Kindling) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n, ok := s.queue.get(ctx)
	if !ok {
		t.Fatal("the queue handed out no issue")
	}
	return n
}

func (s *Kindling) queued(n int) bool {
	return s.queue.any(func(o int) bool { return o == n }, false)
}

func (s *Kindling) jobRunning(n int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running[n] != nil
}

// The queue falls behind when better-ranked issues return on every poll, and
// a freed slot must not wait for it to reach an issue that can use the slot.
// Reject requeuing the waiting issues by rank, which leaves the slot empty
// until one of them is overdue; offering the slot by arrival; and waking
// every waiting issue for a slot that one of them takes.
func TestFreedSlotIsOfferedToTheBestWaitingIssue(t *testing.T) {
	s := slotFixture(1)
	// 1 and 2 only wait on their pull requests. 8 is the better of the two
	// that wait for the slot and asks last. The holder ranks last.
	s.setRanksLocked(map[int]rankKey{
		1: {number: 1, started: true},
		2: {number: 2, started: true},
		7: {number: 7},
		8: {number: 8, priority: p1},
		9: {number: 9},
	})
	finishHolder := holdSlot(t, s, 9)
	finish := make(chan struct{})
	defer close(finish)
	for _, n := range []int{7, 8} {
		if ask(t, s, n, finish) {
			t.Fatalf("#%d started with the only slot held", n)
		}
	}
	s.queue.add(1) // as a poll does
	s.queue.add(2)

	finishHolder()
	eventually(t, "the holder to free its slot", func() bool { return s.heldSlots() == 0 })

	if n := handedOut(t, s); n != 8 {
		t.Fatalf("the queue handed out #%d after the slot freed, want the best waiting issue #8", n)
	}
	if !ask(t, s, 8, finish) {
		t.Fatal("#8 did not take the slot it was offered")
	}
	if s.queued(7) {
		t.Error("#7 was queued for a slot that #8 has taken")
	}
}

// Reject starting whichever issue is observed while a slot is free, which
// passes over a better-ranked issue known to want the slot, and leaving the
// passed-over issue to the queue's order afterwards, where it would wait for
// its turn beside a free slot.
func TestFreeSlotIsLeftToBetterRankedWaitingIssue(t *testing.T) {
	s := slotFixture(1)
	s.setRanksLocked(map[int]rankKey{5: {number: 5}, 6: {number: 6}, 9: {number: 9}})
	finishHolder := holdSlot(t, s, 9)
	finish5, finish6 := make(chan struct{}), make(chan struct{})
	defer close(finish6)
	if ask(t, s, 5, finish5) {
		t.Fatal("#5 started with the only slot held")
	}
	finishHolder()
	eventually(t, "the holder to free its slot", func() bool { return s.heldSlots() == 0 })

	// 6 is observed before the queue hands out 5.
	if ask(t, s, 6, finish6) {
		t.Fatal("#6 took the slot ahead of better-ranked #5, which waits for it")
	}
	if n := handedOut(t, s); n != 5 {
		t.Fatalf("the queue handed out #%d, want #5", n)
	}
	if !ask(t, s, 5, finish5) {
		t.Fatal("#5 did not take the slot left to it")
	}

	// 5 gives the slot back and has no further job: the slot is 6's, without
	// 6 having to wait for a poll or for its turn by age.
	close(finish5)
	eventually(t, "#5 to free its slot", func() bool { return s.heldSlots() == 0 })
	for passes := 0; !s.jobRunning(6); passes++ {
		if passes == 4 {
			t.Fatal("#6 was not given the slot that #5 left")
		}
		if n := handedOut(t, s); n == 6 {
			ask(t, s, 6, finish6)
		} else {
			finishTestPass(s, n, false)
		}
	}
}

// Started work goes on to its next job in the slot it frees. Reject giving
// the slot to an issue that is observed between the job's end and the pass
// that finds its next step, and holding the slot for the finished issue once
// that pass has found no job for it.
func TestFinishedJobKeepsItsSlotUntilItsNextStepIsKnown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		nextJob bool
	}{
		{"its next step is a job", true},
		{"its next step is not a job", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := slotFixture(1)
			s.setRanksLocked(map[int]rankKey{5: {number: 5, started: true}, 6: {number: 6}})
			finishFirst := holdSlot(t, s, 5)
			finish := make(chan struct{})
			defer close(finish)

			finishFirst()
			eventually(t, "#5 to free its slot", func() bool { return s.heldSlots() == 0 })
			if ask(t, s, 6, finish) {
				t.Fatal("#6 took the slot before #5's next step was known")
			}
			if n := handedOut(t, s); n != 5 {
				t.Fatalf("the queue handed out #%d, want #5", n)
			}

			want := 6
			if tc.nextJob {
				want = 5
				if !ask(t, s, 5, finish) {
					t.Fatal("#5 did not get its slot back")
				}
			} else {
				finishTestPass(s, 5, false)
				if n := handedOut(t, s); n != 6 {
					t.Fatalf("the queue handed out #%d, want #6", n)
				}
				ask(t, s, 6, finish)
			}
			if !s.jobRunning(want) || s.heldSlots() != 1 {
				t.Errorf("#%d does not hold the slot", want)
			}
		})
	}
}

// Polls queue better-ranked issues all the time: pull requests that wait, that
// took a step needing no slot, or whose job is running or failed. None of
// them has asked for a slot. Reject leaving a free slot to an issue because of
// its rank and the last action recorded for it, which keeps slots empty beside
// ready work for as long as such issues are queued.
func TestQueuedIssueThatHasNotAskedHoldsNoSlotBack(t *testing.T) {
	for _, tc := range []struct {
		name    string
		last    actionKind
		running bool
	}{
		{"waits", actWait, false},
		{"nothing to do", actNone, false},
		{"took a step without a slot", actQueue, false},
		{"its job failed", actImplement, false},
		{"its job is running", actImplement, true},
		{"never observed", -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := slotFixture(2)
			s.setRanksLocked(map[int]rankKey{1: {number: 1, started: true}, 2: {number: 2}})
			switch {
			case tc.running:
				defer holdSlot(t, s, 1)()
			case tc.last >= 0:
				s.setStatus(observed{issue: github.Issue{Number: 1}}, action{kind: tc.last})
			}
			s.queue.add(1)

			finish := make(chan struct{})
			defer close(finish)
			if !ask(t, s, 2, finish) {
				t.Errorf("#2 left a free slot to queued #1, which has not asked for one")
			}
		})
	}
}

// An offer is one pass. Reject offering a freed slot once, to the best waiting
// issue alone: when that issue no longer wants it, the slot would stay empty
// until the queue reached the next one.
func TestDeclinedOfferPassesToTheNextWaitingIssue(t *testing.T) {
	s := slotFixture(1)
	s.setRanksLocked(map[int]rankKey{5: {number: 5}, 6: {number: 6}, 9: {number: 9}})
	finishHolder := holdSlot(t, s, 9)
	finish := make(chan struct{})
	defer close(finish)
	for _, n := range []int{6, 5} {
		if ask(t, s, n, finish) {
			t.Fatalf("#%d started with the only slot held", n)
		}
	}
	s.queue.add(1) // better-ranked, and not after the slot
	finishHolder()
	eventually(t, "the holder to free its slot", func() bool { return s.heldSlots() == 0 })

	if n := handedOut(t, s); n != 5 {
		t.Fatalf("the queue handed out #%d, want #5", n)
	}
	finishTestPass(s, 5, false) // its pass found no job to start
	if n := handedOut(t, s); n != 6 {
		t.Fatalf("the queue handed out #%d after #5 declined the slot, want #6", n)
	}
	if !ask(t, s, 6, finish) {
		t.Error("#6 did not take the slot")
	}
}

// A draining kindling starts no job, so an issue offered a slot would stay
// waiting and be offered it again at the end of every pass. Reject offering
// while draining, which would keep the loop from ever running out of issues.
func TestDrainOffersNoSlot(t *testing.T) {
	s := slotFixture(1)
	s.setRanksLocked(map[int]rankKey{5: {number: 5}, 9: {number: 9}})
	finishHolder := holdSlot(t, s, 9)
	finish := make(chan struct{})
	defer close(finish)
	if ask(t, s, 5, finish) {
		t.Fatal("#5 started with the only slot held")
	}

	s.Drain()
	finishHolder()
	eventually(t, "the holder to free its slot", func() bool { return s.heldSlots() == 0 })
	finishTestPass(s, 5, true) // a pass that ends during the drain

	if got := s.queue.len(); got != 0 {
		t.Errorf("%d issues queued during a drain, want none", got)
	}
}
