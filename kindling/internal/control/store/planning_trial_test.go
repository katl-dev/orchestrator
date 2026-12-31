package store

import (
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

func trialEligible(issue.Document) (issue.FiledReviewFollowUp, string, bool) {
	return issue.FiledReviewFollowUp{SourcePR: 42}, "", true
}

type rejectTrialShuffle struct{ t *testing.T }

func (r rejectTrialShuffle) Uint64() uint64 {
	r.t.Fatal("reshuffled a partially assigned block")
	return 0
}

// Reject assigning before activation, double-consuming a position, reshuffling
// a partial block after restart, or allowing a twenty-first block.
func TestPlanningTrialAllocatesBalancedBlocks(t *testing.T) {
	s := testStore(t)
	start := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	now := func() time.Time { return start.Add(time.Hour) }
	random := rand.NewPCG(1, 2)
	before, err := s.DecidePlanningTrial(1, now, random, trialEligible)
	if err != nil || before.Decision != nil {
		t.Fatalf("decision before activation = %+v, %v", before, err)
	}
	if err := s.ActivatePlanningTrial(start); err != nil {
		t.Fatal(err)
	}
	first, err := s.DecidePlanningTrial(1, now, random, trialEligible)
	if err != nil || first.Decision == nil || first.Decision.Position != 1 ||
		first.Decision.Source.SourcePR != 42 || !first.Decision.DecidedAt.Equal(now()) {
		t.Fatalf("first decision = %+v, %v", first.Decision, err)
	}
	reopen(t, s)
	if err := s.ActivatePlanningTrial(now()); err != nil {
		t.Fatal(err)
	}
	for n := 2; n <= 10; n++ {
		_, err := s.DecidePlanningTrial(n, now, rejectTrialShuffle{t}, trialEligible)
		if err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	for n := 11; n <= 200; n++ {
		for range 2 {
			wg.Go(func() {
				got, err := s.DecidePlanningTrial(n, now, random, trialEligible)
				if err != nil || got.Decision == nil || got.Decision.Issue != n {
					t.Errorf("issue %d decision = %+v, %v", n, got.Decision, err)
				}
			})
		}
	}
	wg.Wait()

	var arms [200]TrialArm
	for n := 1; n <= 200; n++ {
		got, err := s.ObservePlanningTrial(n, now)
		if err != nil || got.Decision == nil || got.Decision.Position < 1 || got.Decision.Position > 200 {
			t.Fatalf("issue %d decision = %+v, %v", n, got.Decision, err)
		}
		d := got.Decision
		if arms[d.Position-1] != "" {
			t.Fatalf("issue %d reused position %d", n, d.Position)
		}
		arms[d.Position-1] = d.Arm
		if n == 1 && (d.Arm != first.Decision.Arm || d.Position != first.Decision.Position || !d.DecidedAt.Equal(first.Decision.DecidedAt)) {
			t.Fatalf("first decision changed on restart: %+v", d)
		}
		if got.State.Next != 200 || got.State.Closed != "place-limit" || !got.State.Activated.Equal(start) {
			t.Fatalf("state after filling the trial = %+v", got.State)
		}
	}
	for i := 0; i < 200; i += 10 {
		count := map[TrialArm]int{}
		for _, arm := range arms[i : i+10] {
			count[arm]++
		}
		if count[TrialPlanned] != 5 || count[TrialDirect] != 5 {
			t.Errorf("block starting at %d has arms %v", i+1, count)
		}
	}
	firstBlock := [10]TrialArm{"planned", "planned", "planned", "direct", "direct", "planned", "direct", "planned", "direct", "direct"}
	if got := [10]TrialArm(arms[:10]); got != firstBlock {
		t.Fatalf("first block = %v, want the seeded shuffle %v", got, firstBlock)
	}
	if err := s.RecordTrialCrossover(1, "human override"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordTrialCrossover(1, "later trigger"); err != nil {
		t.Fatal(err)
	}
	if err := s.StopPlanningTrial("late safety veto"); err != nil {
		t.Fatal(err)
	}
	reopen(t, s)
	if err := s.ActivatePlanningTrial(now()); err != nil {
		t.Fatal(err)
	}
	got, err := s.DecidePlanningTrial(201, now, random, trialEligible)
	if err != nil || got.Decision != nil || got.State.Closed != "place-limit" || got.State.SafetyStop != "late safety veto" {
		t.Fatalf("decision after place limit and safety veto = %+v, %v", got, err)
	}
	prior, err := s.DecidePlanningTrial(1, now, random, trialEligible)
	if err != nil || prior.Decision == nil || prior.Decision.Crossover != "human override" ||
		prior.Decision.Arm != first.Decision.Arm || prior.Decision.Position != first.Decision.Position {
		t.Fatalf("original assignment after crossover and restart = %+v, %v", prior.Decision, err)
	}
}

func TestPlanningTrialLatchesExpiryAndStop(t *testing.T) {
	for _, stop := range []string{"time-limit", "safety-stop"} {
		t.Run(stop, func(t *testing.T) {
			s := testStore(t)
			start := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
			if err := s.ActivatePlanningTrial(start); err != nil {
				t.Fatal(err)
			}
			deadline := start.Add(84 * 24 * time.Hour)
			before := func() time.Time { return deadline.Add(-time.Nanosecond) }
			d, err := s.DecidePlanningTrial(1, before, nil, trialEligible)
			if err != nil || d.Decision == nil || d.Decision.Position != 1 {
				t.Fatalf("decision just before the deadline = %+v, %v", d, err)
			}

			at := before
			if stop == "safety-stop" {
				if err := s.StopPlanningTrial("first cause"); err != nil {
					t.Fatal(err)
				}
				if err := s.StopPlanningTrial("later cause"); err != nil {
					t.Fatal(err)
				}
			} else {
				at = func() time.Time { return deadline }
			}
			d, err = s.DecidePlanningTrial(2, at, nil, trialEligible)
			if err != nil || d.Decision != nil || d.State.Closed != stop || d.State.Next != 1 {
				t.Fatalf("decision at %s = %+v, %v", stop, d, err)
			}

			reopen(t, s)
			if err := s.ActivatePlanningTrial(deadline); err != nil {
				t.Fatal(err)
			}
			d, err = s.DecidePlanningTrial(2, before, nil, trialEligible)
			if err != nil || d.Decision != nil || d.State.Closed != stop || !d.State.Activated.Equal(start) {
				t.Fatalf("decision after restart and a clock rewind = %+v, %v", d, err)
			}
			if stop == "safety-stop" && d.State.SafetyStop != "first cause" {
				t.Fatalf("safety reason = %q", d.State.SafetyStop)
			}
		})
	}
}
