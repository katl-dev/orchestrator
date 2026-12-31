package control

import (
	"context"
	"io"
	"log/slog"
	"math/rand"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// slotOrder runs the contenders through a single slot and returns the order
// their jobs started in. The slot is held while every contender asks for it, so
// each waits, and then freed; contenders arrive in the given order, which the
// result must not depend on.
func slotOrder(t *testing.T, selected []github.Issue, progress map[int]backlog.Progress, blockedBy map[int][]int, arrival []int) []int {
	t.Helper()
	cfg := &config.Config{Slots: 1}
	s := New(cfg, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	picked := map[int]bool{}
	for _, i := range selected {
		picked[i.Number] = true
	}
	s.rankBy(backlog.Keys(selected, picked, progress, blockedBy))

	const holder = 1000 // never a contender; it ranks last
	gate := make(chan struct{})
	var mu sync.Mutex
	var order []int
	done := map[int]bool{holder: true}
	jobFor := func(n int) func(context.Context, *attempt.Job) error {
		return func(context.Context, *attempt.Job) error {
			mu.Lock()
			defer mu.Unlock()
			order = append(order, n)
			done[n] = true
			return nil
		}
	}
	ask := func(n int, run func(context.Context, *attempt.Job) error) {
		o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: n}}}}
		kind := decide.ActImplement
		switch progress[n] {
		case backlog.InFlight:
			kind = decide.ActReview
			o.PR = &github.PR{Number: n + 70, State: "open"}
		case backlog.NeedsPlan:
			kind = decide.ActPlan
		}
		if err := s.start(context.Background(), o, decide.Action{Kind: kind}, kind.String(), run); err != nil {
			t.Fatal(err)
		}
	}

	ask(holder, func(context.Context, *attempt.Job) error { <-gate; return nil })
	for _, n := range arrival {
		ask(n, jobFor(n))
	}
	close(gate)

	// The main loop: take the best queued issue, ask for its job and end the pass.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		mu.Lock()
		finished := len(order) == len(arrival)
		mu.Unlock()
		if finished {
			break
		}
		n, ok := s.sched.Next(ctx)
		if !ok {
			t.Fatalf("timed out; started %v of %v", order, arrival)
		}
		mu.Lock()
		skip := done[n]
		mu.Unlock()
		if !skip {
			ask(n, jobFor(n))
		}
		finishTestPass(s, n, !skip)
	}
	s.inflight.Wait()
	return order
}

// Reject treating any planner history, including a saved suspension, as a plan.
func TestResyncRanksOnlyPlansInForceAsReady(t *testing.T) {
	f := newFiling(t, "kindling")
	f.edit(func(st *githubtest.State) { st.Issue.User.Login = "me" })
	f.seedReplan("", ledger.Attempt{})
	f.s.setSlots(0)
	for _, tc := range []struct {
		number int
		doc    issue.Document
	}{
		{4, issue.Document{Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.OperatorStoppedRow(config.RolePlanner)}}}},
		{5, issue.Document{Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.FailedRow(config.RolePlanner, "failed")}}}},
		{6, issue.Document{Suspended: &issue.SuspendedJob{Kind: "plan"}}},
	} {
		f.add(githubtest.Labelled(tc.number, "kindling"))
		if err := f.s.store.Edit(tc.number, func(d *issue.Document) { *d = tc.doc }); err != nil {
			t.Fatal(err)
		}
	}

	assertRank := func(stage string) {
		t.Helper()
		for n := 4; n <= 6; n++ {
			if !f.s.ranks.Before(7, n) || f.s.ranks.Of(n).Progress != backlog.NeedsPlan || f.s.ranks.Of(7).Progress != backlog.ReadyToImplement {
				t.Errorf("%s: planned #7 ranks as %+v, planner history #%d as %+v", stage, f.s.ranks.Of(7), n, f.s.ranks.Of(n))
			}
		}
	}
	f.resyncReplanScheduled()
	if selected := f.selection(); len(selected) != 4 || !selected[7] {
		t.Fatalf("selected %v, want all four issues", selected)
	}
	assertRank("after resync")
	for n := 4; n <= 7; n++ {
		if err := f.s.reconcile(t.Context(), n); err != nil {
			t.Fatal(err)
		}
	}
	assertRank("after reconcile")
}

// Reject preserving a ready rank when replanning or reopening retires the plan.
func TestRetiredPlanLosesReadyRank(t *testing.T) {
	for _, retirement := range []string{"replan", "reopen"} {
		t.Run(retirement, func(t *testing.T) {
			f := newFiling(t, "kindling")
			f.edit(func(st *githubtest.State) { st.Issue.User.Login = "me" })
			f.add(githubtest.Prioritised(githubtest.Labelled(5, "kindling"), "p1"))
			f.seedReplan("", ledger.Attempt{})
			f.s.setSlots(0)
			f.resyncReplanScheduled()
			if !f.s.ranks.Before(7, 5) {
				t.Fatal("the plan in force should put #7 ahead of #5")
			}
			switch retirement {
			case "replan":
				decision := decidetest.TriageRow(replanDecision(ledger.TriageChange, ""), decidetest.WithStarted(decidetest.PlanStarted.Add(time.Minute)))
				f.record(decidetest.Planned(), decision,
					ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReplanned, Replan: &ledger.ReplanCompletion{TriageStarted: decision.Started}})
			case "reopen":
				f.edit(func(st *githubtest.State) { st.SetIssueState(7, "closed", "completed") })
				f.record(decidetest.Planned(), ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeCompleted, Completion: &ledger.Completion{PR: 70}})
				f.reopenIssue()
			}

			assertRetired := func(stage string) {
				t.Helper()
				if !f.s.ranks.Before(5, 7) || f.s.ranks.Of(7).Progress != backlog.NeedsPlan {
					t.Errorf("%s retained the ready rank: %+v", stage, f.s.ranks.Of(7))
				}
			}
			f.must()
			assertRetired("reconcile")
			f.s.mu.Lock()
			f.s.setProgressLocked(7, false)
			f.s.mu.Unlock()
			f.resyncReplanScheduled()
			assertRetired("resync")
			f.restartReplan()
			f.resyncReplanScheduled()
			assertRetired("restart")
		})
	}
}

// Reject putting a direct issue behind planning or ignoring its pending replan.
func TestDirectTaskRankFollowsPendingReplan(t *testing.T) {
	f := newFiling(t, "kindling", issue.LabelNoPlan)
	f.edit(func(st *githubtest.State) { st.Issue.User.Login = "me" })
	f.add(githubtest.Prioritised(githubtest.Labelled(5, "kindling"), "p1"))
	f.resyncReplanScheduled()
	if !f.s.ranks.Before(7, 5) {
		t.Fatal("direct issue #7 should be ahead of unplanned p1 #5")
	}

	started := decidetest.PlanStarted
	f.record(ledger.Attempt{
		Role:    ledger.RoleKindling,
		Outcome: ledger.OutcomeReplanned,
		Started: started,
		Triage:  &ledger.Triage{Action: ledger.TriageRedo},
		Replan:  &ledger.ReplanCompletion{TriageStarted: started},
	})
	f.resyncReplanScheduled()
	if !f.s.ranks.Before(5, 7) || f.s.ranks.Of(7).Progress != backlog.NeedsPlan {
		t.Fatalf("direct issue with a pending replan ranks as %+v, want #5 first", f.s.ranks.Of(7))
	}
}

// Reject letting a replan demote an open pull request, or letting a closed
// pull request keep the rank it had while open.
func TestPullRequestRankFollowsClosure(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.s.setSlots(0)
	f.add(githubtest.Prioritised(githubtest.Labelled(5, issue.LabelTask, issue.LabelNoPlan), "p1"))
	f.seedReplan(ledger.OutcomeApprove, ledger.Attempt{})
	replan := decidetest.PlanStarted.Add(time.Minute)
	f.record(ledger.Attempt{
		Role:    ledger.RoleKindling,
		Outcome: ledger.OutcomeReplanned,
		Started: replan,
		Triage:  &ledger.Triage{Action: ledger.TriageRedo},
		Replan:  &ledger.ReplanCompletion{TriageStarted: replan},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	assertRank := func(want backlog.Progress, first int) {
		t.Helper()
		if got := f.s.ranks.Of(7).Progress; got != want || f.s.ranks.Before(7, 5) != (first == 7) {
			t.Fatalf("#7 progress = %v, want %v and #%d first (#5: %+v, #7: %+v)",
				got, want, first, f.s.ranks.Of(5), f.s.ranks.Of(7))
		}
	}
	setPRState := func(state string) {
		f.edit(func(st *githubtest.State) { st.PR.State = state })
	}
	passAfterResync := func() {
		t.Helper()
		f.s.resync(ctx)
		for f.s.queueLen() > 0 {
			if f.stepCapQueue(ctx) == 7 {
				return
			}
		}
		t.Fatal("resync did not queue #7")
	}

	f.s.resync(ctx)
	assertRank(backlog.InFlight, 7)
	f.must()
	assertRank(backlog.InFlight, 7)
	setPRState("closed")
	f.must()
	assertRank(backlog.NeedsPlan, 5)

	setPRState("open")
	f.must()
	assertRank(backlog.InFlight, 7)
	setPRState("closed")
	passAfterResync()
	assertRank(backlog.NeedsPlan, 5)

	f.restartReplan()
	passAfterResync()
	assertRank(backlog.NeedsPlan, 5)
}

// Reject deriving the rank from cap entries alone. Held pull requests do not
// get an entry from the listing, even though their work is already in flight.
func TestResyncRanksHeldPullRequestInFlight(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask, issue.LabelNoPlan)
	f.listCapPR(11)
	f.edit(func(st *githubtest.State) {
		st.OtherPRs[0].Labels = []github.Label{{Name: issue.LabelActionNeeded}}
	})

	f.s.resync(t.Context())

	if _, ok := f.s.board.Entry(11); ok {
		t.Fatal("held pull request has an entry before its pass")
	}
	if got := f.s.ranks.Of(11).Progress; got != backlog.InFlight || !f.s.ranks.Before(11, 7) {
		t.Fatalf("held pull request ranks as %+v, want in flight ahead of #7", f.s.ranks.Of(11))
	}
}

// Reject offering a finished planner's slot using its pre-job rank.
func TestFinishedPlanTakesSlotBeforeAnotherPlanner(t *testing.T) {
	f, h := replanFixture(t, []string{planResult(t), replanDelivery}, "", "printf replacement > replacement.txt")
	f.add(githubtest.Labelled(5, "kindling"))
	f.resyncReplanScheduled()
	if !f.s.ranks.Before(5, 7) {
		t.Fatal("older unplanned issue #5 should rank first before #7 gets a plan")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	o, err := f.s.reader.Read(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	finish := sync.OnceFunc(func() { close(gate) })
	defer finish()
	if err := f.s.start(ctx, o, decide.Action{Kind: decide.ActPlan}, "plan", func(ctx context.Context, j *attempt.Job) error {
		<-gate
		return runPlan(f.s, ctx, j, o)
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.reconcile(ctx, 5); err != nil {
		t.Fatal(err)
	}
	finish()
	f.s.inflight.Wait()
	if n, ok := f.s.sched.Next(ctx); !ok || n != 7 {
		t.Fatalf("after #7's plan the slot went to #%d, want #7", n)
	}
	requireNext(t, f, decide.ActImplement)
	if err := f.reconcileQueued(ctx, 7); err != nil {
		t.Fatal(err)
	}
	f.s.inflight.Wait()
	if len(h.specs) != 2 || f.state().PR == nil {
		t.Fatal("#7 did not implement in the freed slot")
	}
}

// TestSlotGoesByRank fails an implementation that grants the slot in the order
// issues were requeued (the listing is newest first), that prefers the newest
// issue, that takes the waiting issues in map order, or that counts only direct
// dependants.
func TestSlotGoesByRank(t *testing.T) {
	tests := []struct {
		name      string
		selected  []github.Issue
		progress  map[int]backlog.Progress
		blockedBy map[int][]int
		ready     []int // issues that may take a slot
		want      []int
	}{
		{
			// Oldest-first alone would start 5 before 9.
			name:     "planned work before planning",
			selected: []github.Issue{githubtest.Labelled(5), githubtest.Labelled(9), githubtest.Labelled(7)},
			progress: map[int]backlog.Progress{5: backlog.NeedsPlan, 7: backlog.NeedsPlan},
			ready:    []int{5, 9, 7},
			want:     []int{9, 5, 7},
		},
		{
			name:     "unplanned p0 before planned p1",
			selected: []github.Issue{githubtest.Prioritised(githubtest.Labelled(5), "p1"), githubtest.Prioritised(githubtest.Labelled(7), "p0")},
			progress: map[int]backlog.Progress{7: backlog.NeedsPlan},
			ready:    []int{5, 7},
			want:     []int{7, 5},
		},
		{
			name: "in flight before planned before planning",
			selected: []github.Issue{
				githubtest.Prioritised(githubtest.Labelled(5), "p1"),
				githubtest.Prioritised(githubtest.Labelled(7), "p1"),
				githubtest.Labelled(8),
				githubtest.Labelled(9),
			},
			progress:  map[int]backlog.Progress{5: backlog.NeedsPlan, 9: backlog.InFlight},
			blockedBy: map[int][]int{8: {7}},
			ready:     []int{5, 7, 9},
			want:      []int{9, 7, 5},
		},
		{
			name: "p0 progress bands before non-p0 in-flight work",
			selected: []github.Issue{
				githubtest.Labelled(4),
				githubtest.Prioritised(githubtest.Labelled(5), "p0"),
				githubtest.Prioritised(githubtest.Labelled(7), "p0"),
				githubtest.Prioritised(githubtest.Labelled(9), "p0"),
			},
			progress: map[int]backlog.Progress{4: backlog.InFlight, 5: backlog.NeedsPlan, 9: backlog.InFlight},
			ready:    []int{4, 5, 7, 9},
			want:     []int{9, 7, 5, 4},
		},
		{
			// The prioritised issues are the newest, and 9 has higher priority.
			name:     "priority before none, highest first",
			selected: []github.Issue{githubtest.Labelled(3), githubtest.Prioritised(githubtest.Labelled(8), "p2"), githubtest.Prioritised(githubtest.Labelled(9), "p1"), githubtest.Labelled(4)},
			ready:    []int{3, 8, 9, 4},
			want:     []int{9, 8, 3, 4},
		},
		{
			// 9 blocks 5 which blocks 6: two wait on it, one of them indirectly.
			// 4 blocks only 10, and is older. 2 and 3 block nothing.
			name:      "more dependants first, through other issues, then older",
			selected:  []github.Issue{githubtest.Labelled(2), githubtest.Labelled(3), githubtest.Labelled(4), githubtest.Labelled(9), githubtest.Labelled(5), githubtest.Labelled(6), githubtest.Labelled(10)},
			blockedBy: map[int][]int{5: {9}, 6: {5}, 10: {4}},
			ready:     []int{2, 3, 4, 9},
			want:      []int{9, 4, 2, 3},
		},
		{
			name:      "planning follows implementation, then priority and dependants",
			selected:  []github.Issue{githubtest.Labelled(1), githubtest.Prioritised(githubtest.Labelled(2), "p1"), githubtest.Labelled(3), githubtest.Labelled(4)},
			progress:  map[int]backlog.Progress{1: backlog.NeedsPlan, 2: backlog.NeedsPlan},
			blockedBy: map[int][]int{4: {1}},
			ready:     []int{1, 2, 3},
			want:      []int{3, 2, 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The same order from every arrival order, including the reverse
			// of the expected one, shows the choice does not follow arrival.
			rng := rand.New(rand.NewSource(1))
			arrivals := [][]int{slices.Clone(tt.ready), slices.Clone(tt.want)}
			slices.Reverse(arrivals[1])
			for range 10 {
				a := slices.Clone(tt.ready)
				rng.Shuffle(len(a), func(i, j int) { a[i], a[j] = a[j], a[i] })
				arrivals = append(arrivals, a)
			}
			for _, arrival := range arrivals {
				got := slotOrder(t, tt.selected, tt.progress, tt.blockedBy, arrival)
				if !slices.Equal(got, tt.want) {
					t.Fatalf("arrival %v: started %v, want %v", arrival, got, tt.want)
				}
			}
		})
	}
}
