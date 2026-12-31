package control

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func slotFixture(slots int) *Kindling {
	return New(&config.Config{Slots: slots}, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// holdSlot starts an agent job on issue n that holds its slot until the returned
// function is called, and returns once it is running.
func holdSlot(t *testing.T, s *Kindling, n int) (finish func()) {
	t.Helper()
	gate, started := make(chan struct{}), make(chan struct{})
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: n}}}}
	err := s.start(context.Background(), o, decide.Action{Kind: decide.ActImplement}, "implement", func(context.Context, *attempt.Job) error {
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

func startSlotless(t *testing.T, ctx context.Context, s *Kindling, n int, run func(context.Context, *attempt.Job) error) {
	t.Helper()
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: n}}}}
	if err := s.startFree(ctx, o, decide.Action{Kind: decide.ActRebase}, "rebase", run); err != nil {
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

func (s *Kindling) setSlots(n int) {
	s.config().Slots = n
	s.sched.SetSlots(n)
}

// resetScheduler forgets what is queued and who holds or wants a slot, and
// takes the configuration a test has changed since New.
func (s *Kindling) resetScheduler() {
	cfg := s.config()
	s.sched = sched.New(sched.Options{Slots: cfg.Slots, Order: s.ranks, QueueClaims: cfg.IssueStatus.Enabled()})
	s.attempts.Slots = s.sched
}

// rankBy ranks the given issues where the scheduler reads them, without a
// resync's other effects.
func (s *Kindling) rankBy(keys map[int]backlog.Key) {
	for _, k := range keys {
		s.ranks.Set(k)
	}
}

func (s *Kindling) countSlots(match func(sched.Slot) bool) int {
	count := 0
	for _, st := range s.sched.Snapshot().Slots {
		if match(st) {
			count++
		}
	}
	return count
}

func (s *Kindling) heldSlots() int {
	return s.countSlots(func(st sched.Slot) bool { return st.Held })
}

func (s *Kindling) claimCount() int {
	return s.countSlots(func(st sched.Slot) bool { return st.Claims })
}

func (s *Kindling) waitsForSlot(n int) bool { return s.sched.Snapshot().Slots[n].Waits }

func (s *Kindling) queueLen() int { return len(s.sched.Snapshot().Queued) }

func (s *Kindling) queued(n int) bool { return slices.Contains(s.sched.Snapshot().Queued, n) }

// takeSlot gives n a slot without a job in kindling.
func takeSlot(t *testing.T, s *Kindling, n int) {
	t.Helper()
	if !s.sched.Start(n, true) {
		t.Fatalf("no free slot for #%d", n)
	}
}

// claimSlot has job n claim a slot, which it keeps until the test ends.
func claimSlot(t *testing.T, s *Kindling, n int) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.sched.WithSlot(ctx, n, func() error { <-ctx.Done(); return nil })
	}()
	t.Cleanup(func() { cancel(); <-done })
	eventually(t, "the claim", func() bool {
		st := s.sched.Snapshot().Slots[n]
		return st.Claims || st.Held
	})
}

// interruptForP0 has a p0 ask for the only slot, which interrupts its holder.
func interruptForP0(t *testing.T, s *Kindling, p0Issue int) {
	t.Helper()
	s.rankBy(map[int]backlog.Key{p0Issue: {Number: p0Issue, Priority: backlog.P0}})
	s.setSlots(1)
	if s.sched.Start(p0Issue, true) {
		t.Fatal("the p0 found a free slot")
	}
}

// A rebase that took a slot for its git work would never start while agents hold
// every slot; and one that took no slot but did not run as a tracked job would
// not be in status or awaited by the drain.
func TestSlotlessJobRunsWithEverySlotHeldAndIsNotCounted(t *testing.T) {
	s := slotFixture(2)
	holdSlot(t, s, 1)
	holdSlot(t, s, 2)

	release, ran := make(chan struct{}), make(chan struct{})
	startSlotless(t, context.Background(), s, 3, func(context.Context, *attempt.Job) error {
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
	startSlotless(t, context.Background(), s, 1, func(context.Context, *attempt.Job) error {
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
	s.rankBy(map[int]backlog.Key{1: {Number: 1, Priority: backlog.P0}})
	s.sched.Add(1)
	for _, n := range []int{9, windowJob, 7} {
		takeSlot(t, s, n)
	}
	claimSlot(t, s, 12)
	s.mu.Lock()
	s.running[7] = &attempt.Job{Kind: "implement", Started: start}
	s.running[9] = &attempt.Job{Kind: "implement", Started: start}
	s.running[12] = &attempt.Job{Kind: "rebase", Started: start}
	s.window = &attempt.Job{Kind: "window-review", Started: start}
	s.mu.Unlock()

	s.running[7].NoteAttempt(&ledger.Attempt{Role: config.RoleImplementer, Profile: "one/a/low", Started: start})
	s.window.NoteAttempt(&ledger.Attempt{Role: config.RoleArchitecture, Profile: "two/c/low", Started: start})
	defer s.running[9].ShowStep("running checks")()
	defer s.running[12].ShowStep("rebasing")()
	s.setStatus(observe.Observation{
		Facts: decide.Facts{
			Snapshot: issue.Snapshot{
				Issue: github.Issue{Number: 7},
				Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
					{Role: config.RolePlanner, Outcome: "done", Started: last, Cost: 1.5},
				}},
			},
		},
	}, decide.Action{Kind: decide.ActImplement})

	st := s.snapshot()
	wantSlots := []status.SlotState{
		{State: "held", Job: &status.JobState{Number: 7, Kind: "implement", Activity: "implementer (one/a/low)", Role: config.RoleImplementer, Profile: "one/a/low", Started: start, Spend: 1.5, Last: "planner done", LastAt: last}},
		{State: "held", Job: &status.JobState{Number: 9, Kind: "implement", Activity: "running checks", Started: start}},
		{State: "held", Job: &status.JobState{Kind: "window-review", Activity: config.RoleArchitecture + " (two/c/low)", Role: config.RoleArchitecture, Profile: "two/c/low", Started: start}},
		{State: "free"},
	}
	wantSlotless := []status.JobState{{Number: 12, Kind: "rebase", Activity: "waiting for a slot", Started: start}}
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
			s.rankBy(map[int]backlog.Key{
				1: {Number: 1, Priority: backlog.P1},
				2: {Number: 2, Priority: backlog.P2},
				3: {Number: 3, Priority: backlog.P0},
			})
			s.mu.Lock()
			s.running[1] = &attempt.Job{Kind: "implement"}
			s.running[2] = &attempt.Job{Kind: "implement"}
			s.mu.Unlock()
			takeSlot(t, s, 1)
			takeSlot(t, s, 2)

			child, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			if err := s.sched.BeginTurn(child, 2, stop, false); err != nil {
				t.Fatal(err)
			}
			if tc.name == "reload" {
				s.setSlots(1)
			} else {
				s.mu.Lock()
				s.running[3] = &attempt.Job{Kind: "implement"}
				s.mu.Unlock()
				claimSlot(t, s, 3)
			}
			if !errors.Is(context.Cause(child), sched.ErrSlotInterrupted) {
				t.Fatal("yield did not interrupt the turn")
			}
			st := s.snapshot()
			if len(st.SlotRows) != 2 || st.SlotRows[1].State != tc.reason || st.SlotRows[1].Job == nil ||
				st.SlotRows[1].Job.Number != 2 || st.SlotRows[1].Job.Activity != "preparing the job" {
				t.Fatalf("before the yield, got slot rows %+v", st.SlotRows)
			}

			s.sched.EndTurn(2)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- s.sched.BeginTurn(ctx, 2, nil, false) }()
			defer func() {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Errorf("canceling the paused job's slot claim returned %v, want context.Canceled", err)
				}
			}()
			eventually(t, "the paused job to claim a slot", func() bool { return s.claimCount() == 1 })
			st = s.snapshot()
			want := []status.JobState{{Number: 2, Kind: "implement", Activity: "waiting for a slot after " + tc.reason}}
			if len(st.SlotRows) != st.Slots || !reflect.DeepEqual(st.SlotlessJobs, want) {
				t.Fatalf("after the yield, got slot rows %+v and jobs without a slot %+v", st.SlotRows, st.SlotlessJobs)
			}
		})
	}
}

// ask stands in for a pass over issue n that finds a job to start: it asks for
// a slot and ends the pass. It reports whether the job started; the job holds
// its slot until finish is closed.
func ask(t *testing.T, s *Kindling, n int, finish <-chan struct{}) bool {
	t.Helper()
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: n}}}}
	err := s.start(context.Background(), o, decide.Action{Kind: decide.ActPlan}, "plan", func(context.Context, *attempt.Job) error {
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
	need := sched.NoSlot
	if requestedSlot {
		need = sched.JobSlot
	}
	s.sched.Settle(n, need)
	s.sched.Done(n)
}

func (s *Kindling) jobRunning(n int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running[n] != nil
}

// Polls queue better-ranked issues all the time: pull requests that wait, that
// took a step needing no slot, or whose job is running or failed. None of
// them has asked for a slot. Reject leaving a free slot to an issue because of
// its rank and the last action recorded for it, which keeps slots empty beside
// ready work for as long as such issues are queued.
func TestQueuedIssueThatHasNotAskedHoldsNoSlotBack(t *testing.T) {
	for _, tc := range []struct {
		name    string
		last    decide.ActionKind
		running bool
	}{
		{"waits", decide.ActWait, false},
		{"nothing to do", decide.ActNone, false},
		{"took a step without a slot", decide.ActQueue, false},
		{"its job failed", decide.ActImplement, false},
		{"its job is running", decide.ActImplement, true},
		{"never observed", -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := slotFixture(2)
			s.rankBy(map[int]backlog.Key{1: {Number: 1}, 2: {Number: 2, Progress: backlog.NeedsPlan}})
			switch {
			case tc.running:
				defer holdSlot(t, s, 1)()
			case tc.last >= 0:
				s.setStatus(observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: 1}}}}, decide.Action{Kind: tc.last})
			}
			s.sched.Add(1)

			finish := make(chan struct{})
			defer close(finish)
			if !ask(t, s, 2, finish) {
				t.Errorf("#2 left a free slot to queued #1, which has not asked for one")
			}
		})
	}
}
