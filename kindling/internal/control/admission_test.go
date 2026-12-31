package control

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// The cap on open pull requests and the slot are decided under two locks.
// Reject releasing the first before the lane holds the place, which starts both
// first implementations, and taking the slot before the cap refuses the job,
// which leaves a slot held or waited for by a job that does not exist.
func TestConcurrentStartsShareTheLastPlaceUnderTheCap(t *testing.T) {
	for range 200 {
		s := slotFixture(2)
		s.config().Limits.OpenPRs = 1
		finish := make(chan struct{})
		var starts sync.WaitGroup
		for _, n := range []int{1, 2} {
			starts.Go(func() {
				o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: n}}}}
				if err := s.start(context.Background(), o, decide.Action{Kind: decide.ActImplement}, "implement", func(context.Context, *attempt.Job) error {
					<-finish
					return nil
				}); err != nil {
					t.Error(err)
				}
			})
		}
		starts.Wait()

		winner, other := 1, 2
		if s.jobRunning(2) {
			winner, other = 2, 1
		}
		if !s.jobRunning(winner) || s.jobRunning(other) {
			t.Fatalf("running: #1 %t, #2 %t, want one of them", s.jobRunning(1), s.jobRunning(2))
		}
		if s.heldSlots() != 1 || s.waitsForSlot(other) {
			t.Fatalf("%d slots held and #%d waits = %t, want 1 and no wait at the cap", s.heldSlots(), other, s.waitsForSlot(other))
		}
		close(finish)
		s.inflight.Wait()
	}
}

// A job starts and ends in kindling's records and in the scheduler. Reject
// making either change in two steps: status then shows a slot without its job
// or an admitted job without its slot, and the pass that follows a job finds it
// still running and drops the issue's next step.
func TestJobAndItsSlotChangeTogether(t *testing.T) {
	s := slotFixture(1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stop := make(chan struct{})
	var watch sync.WaitGroup
	watch.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			st := s.snapshot()
			if len(st.SlotlessJobs) != 0 {
				t.Errorf("a job that takes a slot runs without one: %+v", st.SlotlessJobs)
				return
			}
			for _, row := range st.SlotRows {
				if row.Job != nil && row.Job.Kind == "" {
					t.Errorf("a slot is held without a job: %+v", row)
					return
				}
			}
		}
	})

	s.sched.Add(1)
	for range 1000 {
		n, ok := s.sched.Next(ctx)
		if !ok {
			t.Error("the issue of an ended job got no further pass")
			break
		}
		if s.jobRunning(n) { // as in reconcile, the job's end queues the next pass
			s.sched.Settle(n, sched.NoSlot)
			s.sched.Done(n)
			continue
		}
		if err := s.start(ctx, observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: n}}}}, decide.Action{Kind: decide.ActPlan}, "plan", func(context.Context, *attempt.Job) error { return nil }); err != nil {
			t.Error(err)
			break
		}
		s.sched.Settle(n, sched.JobSlot)
		s.sched.Done(n)
	}
	close(stop)
	watch.Wait()
	s.inflight.Wait()
}

// A pass can see a plan in force while a resync, which holds mu, replaces the
// ranks. Reject marking the ranking that is about to go, which loses the mark
// until the next resync.
func TestPlanningRankSurvivesAConcurrentResync(t *testing.T) {
	s := slotFixture(1)
	s.mu.Lock()
	next := backlog.NewRanking(map[int]backlog.Key{6: {Number: 6, Progress: backlog.NeedsPlan}, 7: {Number: 7, Progress: backlog.NeedsPlan}})
	marked := make(chan struct{})
	go func() {
		s.mu.Lock()
		s.setProgressLocked(7, false)
		s.mu.Unlock()
		close(marked)
	}()
	select {
	case <-marked: // it did not wait for the resync
	case <-time.After(20 * time.Millisecond):
	}
	s.ranks = next
	s.mu.Unlock()
	<-marked

	if !s.ranks.Before(7, 6) {
		t.Error("the resync lost the rank of #7 with a plan in force")
	}
}
