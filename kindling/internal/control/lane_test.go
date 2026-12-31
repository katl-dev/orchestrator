package control

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// entry is the place issue n holds, or the zero Entry.
func (f *fixture) entry(n int) lane.Entry {
	e, _ := f.s.board.Entry(n)
	return e
}

// lanePR is issue n's approved, green pull request, behind the default branch,
// whose number is 70+n. Lower issue numbers rank first.
//
// Deliberate duplication: lanePR in decide/lane_test.go builds the same facts. Join
// them if a third package needs them.
func lanePR(n int, edit ...func(*observe.Observation)) observe.Observation {
	o := observe.Observation{
		Facts: decide.Facts{
			Snapshot: issue.Snapshot{
				Issue:  github.Issue{Number: n, State: "open"},
				PR:     &github.PR{Number: 70 + n, State: "open"},
				CI:     issue.CISuccess,
				Review: &issue.Review{Head: "h", Verdict: ledger.OutcomeApprove},
			},
			Behind: true,
		},
	}
	o.PR.Head.SHA = "h"
	for _, e := range edit {
		e(&o)
	}
	return o
}

// bareKindling is a loop with no configuration, for what needs only the board.
func bareKindling() *Kindling { return &Kindling{cfg: holding(&config.Config{})} }

// Reject classifying an issue by its label when REST omits the field name
// or failing the observation when the lookup fails.
func TestLaneResolvesRESTPriority(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failLookup bool
		wantP0     bool
	}{
		{name: "field wins"},
		{name: "lookup fails", failLookup: true, wantP0: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "priority/p0")
			f.addOpenPR()
			f.edit(func(st *githubtest.State) {
				st.Issue.FieldValues = githubtest.PriorityValue("p1")
				st.StripFieldNames = true
				st.FailFieldLookup = tc.failLookup
			})
			var logs bytes.Buffer
			f.clientLogs.capture(&logs, slog.LevelInfo)
			o, err := f.s.reader.Read(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			f.s.noteLane(&o)
			if o.Place.P0 != tc.wantP0 {
				t.Errorf("lane marks issue as p0 = %v, want %v", o.Place.P0, tc.wantP0)
			}
			if tc.failLookup {
				if strings.Count(logs.String(), "level=WARN") != 1 ||
					!strings.Contains(logs.String(), "repository=o/r") ||
					!strings.Contains(logs.String(), "injected field lookup failure") {
					t.Errorf("want one warning identifying repository and lookup error, got %q", &logs)
				}
			} else if logs.Len() != 0 {
				t.Errorf("successful lookup logged %q", &logs)
			}
		})
	}
}

// Reject rebasing whichever pull request reconciles first after a start, before
// kindling has seen the better-ranked ones.
func TestNoPullRequestRebasesUntilEveryIssueIsSeen(t *testing.T) {
	s := bareKindling()
	s.sched = sched.New(sched.Options{Order: &backlog.Ranking{}})
	s.mu.Lock()
	s.revisit.Await([]github.Issue{{Number: 3}, {Number: 5}})
	s.mu.Unlock()

	o := lanePR(5)
	s.noteLane(&o)
	if act := derive(o, decidetest.Limits); act.Kind != decide.ActWait {
		t.Errorf("before every issue is seen: %v (%s), want wait", act.Kind, act.Reason)
	}

	s.reconciled(3)
	s.reconciled(5)
	o = lanePR(5)
	s.noteLane(&o)
	if act := derive(o, decidetest.Limits); act.Kind != decide.ActRebase {
		t.Errorf("once every issue is seen: %v (%s), want rebase", act.Kind, act.Reason)
	}
}

func implementationCapFixture(t *testing.T, cap int, h *scriptedReviewer) (*fixture, context.Context) {
	t.Helper()
	f := priorityFixture(t, issue.LabelTask, issue.LabelNoPlan)
	cfg := f.s.config()
	f.s.setSlots(4)
	cfg.Limits.OpenPRs = cap
	cfg.Models, cfg.Roles = independenceConfig()
	cfg.Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.fakeDelivery(h)
	f.edit(func(st *githubtest.State) { st.TrackPR, st.CIStatus = true, "in_progress" })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(func() {
		cancel()
		f.s.inflight.Wait()
	})
	return f, ctx
}

func (f *fixture) listCapPR(n int) {
	f.t.Helper()
	f.add(githubtest.Labelled(n, issue.LabelTask))
	head := f.repo.Commit(issue.BranchName(n), map[string]string{"change.txt": "change\n"}, "change")
	pr := githubtest.OpenPR(head, true)
	pr.Number, pr.Base.Ref, pr.Head.Ref = 70+n, "main", issue.BranchName(n)
	f.edit(func(st *githubtest.State) { st.OtherPRs = append(st.OtherPRs, *pr) })
}

func (f *fixture) requireCapWait(n, count int) {
	f.t.Helper()
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	st := shown(f.s, n)
	if f.s.running[n] != nil || !f.s.board.Capped(n) || f.s.waitsForSlot(n) || st.Action != decide.ActWait.String() ||
		!strings.Contains(st.Reason, fmt.Sprintf("%d open", count)) || !strings.Contains(st.Reason, "limits.open_prs is") {
		f.t.Fatalf("issue #%d: running %t, capped %t, waiting for slot %t, status %+v. Want a cap wait with count %d",
			n, f.s.running[n] != nil, f.s.board.Capped(n), f.s.waitsForSlot(n), st, count)
	}
}

func (f *fixture) stepCapQueue(ctx context.Context) int {
	f.t.Helper()
	n, ok := f.s.sched.Next(ctx)
	if !ok {
		f.t.Fatal("expected a queued issue")
	}
	if err := f.reconcileQueued(ctx, n); err != nil {
		f.t.Fatalf("reconcile #%d: %v", n, err)
	}
	return n
}

func capMetResult() string {
	return mustTemplated(author.ImplementerResult{
		Status: ledger.OutcomeMet,
		Met:    author.MetClaim{Account: "The default branch already contains the change.", Refs: []string{"a.txt"}},
	})
}

func (f *fixture) requirePlanWait(n, count int) {
	f.t.Helper()
	st := shown(f.s, n)
	if st.Action != decide.ActWait.String() || !strings.Contains(st.Reason, "limits.planned_ahead is 1") ||
		!strings.Contains(st.Reason, fmt.Sprintf("%d first implementations", count)) {
		f.t.Fatalf("issue #%d status %+v, want a planning wait with count %d and limit 1", n, st, count)
	}
}

func (f *fixture) syncPlanningQueue(ctx context.Context) {
	f.t.Helper()
	f.s.resync(ctx)
	for f.s.queueLen() > 0 {
		n, ok := f.s.sched.Next(ctx)
		if !ok {
			f.t.Fatal("expected an issue queued by resync")
		}
		if err := f.s.reconcileListed(ctx, n); err != nil {
			f.t.Fatalf("reconcile #%d: %v", n, err)
		}
		f.s.reconciled(n)
		f.s.sched.Done(n)
	}
}

// Reject counting only cap waits. Once a place opens, the two ready issues
// wait for slots instead, leaving one of them without a place.
func TestPlannedAheadCountsImplementationsWaitingForSlots(t *testing.T) {
	f, ctx := implementationCapFixture(t, 1, &scriptedReviewer{})
	f.s.setSlots(0)
	f.s.config().Limits.PlannedAhead = 1
	f.listCapPR(11)
	f.add(githubtest.Labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.add(githubtest.Labelled(9, issue.LabelTask))
	f.syncPlanningQueue(ctx)
	f.requirePlanWait(9, 2)

	f.edit(func(st *githubtest.State) { st.OtherPRs[0].State = "closed" })
	f.s.requeueAfterMerge(11)
	for f.s.queueLen() > 0 {
		f.stepCapQueue(ctx)
	}
	for _, n := range []int{7, 8} {
		if f.s.board.Capped(n) || !f.s.waitsForSlot(n) {
			t.Fatalf("issue #%d should now be waiting for a slot", n)
		}
	}
	if err := f.s.reconcile(ctx, 9); err != nil {
		t.Fatal(err)
	}
	f.requirePlanWait(9, 1)
}

// Reject requiring another resync after a merge to start a held plan.
func TestPlannedAheadStartsAfterMerge(t *testing.T) {
	h := &scriptedReviewer{results: []string{capMetResult(), planResult(t)}}
	f, ctx := implementationCapFixture(t, 1, h)
	cfg := f.s.config()
	f.s.setSlots(0)
	cfg.Limits.PlannedAhead = 1
	cfg.Self = config.Self{}
	cfg.Roles[config.RolePlanner] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.approvedPR(write(t, "docs/merge.md"))
	f.add(githubtest.Labelled(8, issue.LabelTask))
	f.add(githubtest.Labelled(9, issue.LabelTask, issue.LabelNoPlan))
	f.syncPlanningQueue(ctx)
	if err := f.s.reconcile(ctx, 8); err != nil {
		t.Fatal(err)
	}
	f.requirePlanWait(8, 1)

	f.edit(func(st *githubtest.State) { st.CIStatus = "completed" })
	f.must()
	if !githubtest.MergeRequested(f.state()) {
		t.Fatalf("pull request did not merge: %+v", shown(f.s, 7))
	}
	if !f.s.queued(8) {
		t.Fatal("the merge did not queue the held plan")
	}
	// The merged issue's filing pass is independent of the planner wakeup.
	if n, ok := f.s.sched.Next(ctx); !ok || n != 7 {
		t.Fatalf("first queued issue after merge = #%d, want #7", n)
	}
	f.s.sched.Done(7)
	f.s.setSlots(1)
	if n := f.stepCapQueue(ctx); n != 9 {
		t.Fatalf("next queued issue after merge = #%d, want ready direct task #9", n)
	}
	f.s.inflight.Wait()
	if n := f.stepCapQueue(ctx); n != 9 {
		t.Fatalf("queued issue after direct task finished = #%d, want #9 for closure", n)
	}
	if n := f.stepCapQueue(ctx); n != 8 {
		t.Fatalf("next queued issue after closure = #%d, want held planner #8", n)
	}
	f.s.inflight.Wait()
	doc, err := f.s.store.Load(8)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Ledger.LastPlanned() == nil {
		t.Fatalf("issue #8 ledger %+v, want a completed plan", doc.Ledger)
	}
}

// Reject requiring another resync after a hold or closure, and keeping
// an implementation in the count after resync finds a new blocker.
func TestPlannedAheadRequeuesWhenBacklogFalls(t *testing.T) {
	for _, change := range []string{"hold", "closure", "blocker"} {
		t.Run(change, func(t *testing.T) {
			f, ctx := implementationCapFixture(t, 1, &scriptedReviewer{})
			f.s.setSlots(0)
			f.s.config().Limits.PlannedAhead = 1
			f.listCapPR(11)
			f.add(githubtest.Labelled(8, issue.LabelTask))
			f.add(githubtest.Labelled(10))
			f.syncPlanningQueue(ctx)
			f.requirePlanWait(8, 1)
			switch change {
			case "hold":
				f.edit(func(st *githubtest.State) {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
				})
				f.must()
			case "closure":
				f.edit(func(st *githubtest.State) { st.SetIssueState(7, "closed", "not_planned") })
				f.must()
			case "blocker":
				f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{7: {10}} })
				f.s.resync(ctx)
			}
			if !f.s.queued(8) {
				t.Fatal("the held plan was not queued")
			}
			for f.s.queueLen() > 0 {
				f.stepCapQueue(ctx)
			}
			if st := shown(f.s, 8); st.Action != decide.ActPlan.String() || !f.s.waitsForSlot(8) {
				t.Fatalf("issue #8 status %+v, want a plan waiting for a slot", st)
			}
		})
	}
}

// Reject starting the first plan against an empty backlog on startup, or
// leaving it waiting after the last issue's pass finds room.
func TestPlannedAheadWaitsForFirstSync(t *testing.T) {
	h := &scriptedReviewer{results: []string{planResult(t)}}
	f, ctx := implementationCapFixture(t, 1, h)
	cfg := f.s.config()
	f.s.setSlots(1)
	cfg.Limits.PlannedAhead = 1
	cfg.Roles[config.RolePlanner] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.edit(func(st *githubtest.State) { st.Issue.Labels = labelsNamed(issue.LabelTask) })
	f.add(githubtest.Labelled(8, issue.LabelTask, issue.LabelActionNeeded))
	f.s.resync(ctx)

	if n := f.stepCapQueue(ctx); n != 7 {
		t.Fatalf("first pass = #%d, want #7", n)
	}
	f.s.reconciled(7)
	f.requirePlanWait(7, 0)
	if st := shown(f.s, 7); !strings.Contains(st.Reason, "first pass over ready issues") {
		t.Fatalf("issue #7 status %+v, want a startup wait", st)
	}
	if n := f.stepCapQueue(ctx); n != 8 {
		t.Fatalf("second pass = #%d, want #8", n)
	}
	f.s.reconciled(8)
	if f.s.queueLen() != 1 {
		t.Fatal("the pending plan was not queued on first sync")
	}
	if n := f.stepCapQueue(ctx); n != 7 {
		t.Fatalf("pass after first sync = #%d, want #7", n)
	}
	f.s.inflight.Wait()
	if a := f.lastAttempt(config.RolePlanner); a.Outcome != ledger.OutcomeDone {
		t.Fatalf("planner attempt = %+v, want a completed plan", a)
	}
}

// Reject admitting both first implementations from observations of the same
// last place, or treating the second issue as waiting for a slot.
func TestImplementationCapRecountsStaleObservations(t *testing.T) {
	h := &scriptedReviewer{results: []string{capMetResult()}, scripts: []string{holdChild}}
	f, ctx := implementationCapFixture(t, 2, h)
	f.listCapPR(11)
	f.add(githubtest.Labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.s.resync(ctx)
	var observations []observe.Observation
	var actions []decide.Action
	for _, n := range []int{7, 8} {
		o, err := f.s.reader.Read(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		f.s.noteLane(&o)
		act := deriveUnder(f.s, o, f.s.config().Limits)
		if act.Kind != decide.ActImplement {
			t.Fatalf("issue #%d: %s (%s), want implement", n, act.Kind, act.Reason)
		}
		observations, actions = append(observations, o), append(actions, act)
	}
	for i, o := range observations {
		act := actions[i]
		if err := f.s.start(ctx, o, act, act.Kind.String(), func(ctx context.Context, j *attempt.Job) error {
			return runImplement(f.s, ctx, j, o, act)
		}); err != nil {
			t.Fatal(err)
		}
	}
	waitSwitchMarker(t, f.s.ws.IssueWorktree(7), "ready")
	f.requireCapWait(8, 2)
}

// Reject pruning a running implementation during resync, or releasing its
// place after it ends without promptly reconsidering capped issues.
func TestImplementationCapRequeuesAfterWorkEndsWithoutPR(t *testing.T) {
	h := &scriptedReviewer{results: []string{capMetResult(), capMetResult()}, scripts: []string{holdChild, holdChild}}
	f, ctx := implementationCapFixture(t, 1, h)
	f.s.resync(ctx)
	if n := f.stepCapQueue(ctx); n != 7 {
		t.Fatalf("first issue = #%d, want #7", n)
	}
	work := f.s.ws.IssueWorktree(7)
	waitSwitchMarker(t, work, "ready")
	f.add(githubtest.Labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.add(githubtest.Labelled(9, issue.LabelTask, issue.LabelNoPlan))
	f.s.resync(ctx)
	for f.s.queueLen() > 0 {
		f.stepCapQueue(ctx)
	}
	f.requireCapWait(8, 1)
	f.requireCapWait(9, 1)
	releaseSwitchChild(t, work)
	f.s.inflight.Wait()
	if n := f.stepCapQueue(ctx); n != 7 {
		t.Fatalf("finished issue = #%d, want #7", n)
	}
	if st := f.state(); st.PR != nil || st.Issue.State != "closed" {
		t.Fatalf("the first issue ended with state %q and PR %v, want closure without a PR", st.Issue.State, st.PR)
	}
	for _, want := range []int{8, 9} {
		if n := f.stepCapQueue(ctx); n != want {
			t.Fatalf("after release: issue #%d, want #%d", n, want)
		}
	}
	waitSwitchMarker(t, f.s.ws.IssueWorktree(8), "ready")
	f.requireCapWait(9, 1)
}

// Reject releasing at job end when a push landed but the PR write failed.
func TestImplementationCapKeepsFinishedBranchAfterPRFailure(t *testing.T) {
	h := &scriptedReviewer{results: []string{replanDelivery}, scripts: []string{"printf finished > result.txt"}}
	f, ctx := implementationCapFixture(t, 1, h)
	f.add(githubtest.Labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.edit(func(st *githubtest.State) { st.FailOn = "POST pulls" })
	f.s.resync(ctx)
	if n, ok := f.s.sched.Next(ctx); !ok || n != 7 {
		t.Fatalf("first issue = #%d, want #7", n)
	}
	if err := f.s.reconcileListed(ctx, 7); err != nil {
		t.Fatal(err)
	}
	f.s.sched.Done(7)
	f.s.inflight.Wait()
	if st, last := f.state(), f.document().Ledger.LastAuthor(config.RoleImplementer); st.FailOn != "" || st.PR != nil || last == nil || last.Outcome != ledger.OutcomeDone || last.Head == "" {
		t.Fatalf("want a delivered branch and failed PR creation. PR = %v, fail = %q, author = %+v", st.PR, st.FailOn, last)
	}
	if n := f.stepCapQueue(ctx); n != 8 {
		t.Fatalf("after the failed job: issue #%d, want #8", n)
	}
	f.requireCapWait(8, 1)
	f.s.resync(ctx)
	if !f.s.queued(7) {
		t.Fatal("resync did not queue the branch awaiting its PR")
	}
	f.must()
	if f.state().PR == nil {
		t.Fatal("the next pass did not open the PR")
	}
	if err := f.s.reconcile(ctx, 8); err != nil {
		t.Fatal(err)
	}
	f.requireCapWait(8, 1)
}

type capPRGate struct {
	githubtest.GitHub
	created chan struct{}
	release chan struct{}
}

func (g capPRGate) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := g.GitHub.RoundTrip(r)
	if r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls" && err == nil && resp.StatusCode < 300 {
		close(g.created)
		select {
		case <-g.release:
		case <-r.Context().Done():
		}
	}
	return resp, err
}

// Reject counting a newly listed PR alongside its still-running job, or
// losing or duplicating that place when the job's next pass records the PR.
func TestImplementationCapCountsPRAndRunningJobOnce(t *testing.T) {
	h := &scriptedReviewer{results: []string{replanDelivery, capMetResult()}, scripts: []string{"printf finished > result.txt", holdChild}}
	f, ctx := implementationCapFixture(t, 2, h)
	tracker := capPRGate{githubtest.GitHub{File: f.file, Origin: f.repo.Origin}, make(chan struct{}), make(chan struct{})}
	f.transport.use(tracker)
	if err := f.s.reconcile(ctx, 7); err != nil {
		t.Fatal(err)
	}
	select {
	case <-tracker.created:
	case <-ctx.Done():
		t.Fatal("the implementation did not create its PR")
	}
	f.add(githubtest.Labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.add(githubtest.Labelled(9, issue.LabelTask, issue.LabelNoPlan))
	f.s.resync(ctx)
	if err := f.s.reconcile(ctx, 8); err != nil {
		t.Fatal(err)
	}
	waitSwitchMarker(t, f.s.ws.IssueWorktree(8), "ready")
	checkThird := func() {
		t.Helper()
		if err := f.s.reconcile(ctx, 9); err != nil {
			t.Fatal(err)
		}
		f.requireCapWait(9, 2)
	}
	checkThird()
	close(tracker.release)
	eventually(t, "first implementation finished", func() bool {
		f.s.mu.Lock()
		defer f.s.mu.Unlock()
		return f.s.running[7] == nil
	})
	f.must()
	checkThird()
}

// Reject keeping a closed pull request in the cap or leaving capped work
// waiting after the close has been observed.
func TestImplementationCapRequeuesAfterPRCloses(t *testing.T) {
	h := &scriptedReviewer{results: []string{capMetResult()}, scripts: []string{holdChild}}
	f, ctx := implementationCapFixture(t, 1, h)
	f.listCapPR(11)
	f.add(githubtest.Labelled(12))
	f.s.resync(ctx)
	for f.s.queueLen() > 0 {
		f.stepCapQueue(ctx)
	}
	f.requireCapWait(7, 1)
	f.edit(func(st *githubtest.State) {
		st.OtherPRs[0].State = "closed"
		st.Edges = map[int][]int{11: {12}}
	})
	if err := f.s.reconcile(ctx, 11); err != nil {
		t.Fatal(err)
	}
	if !f.s.queued(7) {
		t.Fatal("the capped issue was not requeued after the close")
	}
	if err := f.s.reconcile(ctx, 7); err != nil {
		t.Fatal(err)
	}
	waitSwitchMarker(t, f.s.ws.IssueWorktree(7), "ready")
}

// Reject recovering a place from an old delivery while its replacement plan
// is running after triage closed the original pull request.
func TestImplementationCapSkipsRunningReplan(t *testing.T) {
	f, _ := setupReplanFixture(priorityFixture(t), []string{
		triageResult(t, ledger.TriageChange, ledger.PrClose),
		planResult(t),
		capMetResult(),
	}, "", holdChild, holdChild)
	f.s.setSlots(4)
	f.s.config().Limits.OpenPRs = 1
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelTask})
	})
	f.seedReplan(ledger.OutcomeDesign, decidetest.AttemptRow(""))
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActUnblock)
	if f.state().PR.State != "closed" || branchPushed(f) {
		t.Fatal("triage did not close the PR and delete its branch")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(func() {
		cancel()
		f.s.inflight.Wait()
	})
	if next := f.next(); next.Kind != decide.ActPlan {
		t.Fatalf("next = %s (%s), want replacement plan", next.Kind, next.Reason)
	}
	if err := f.s.reconcile(ctx, 7); err != nil {
		t.Fatal(err)
	}
	waitSwitchMarker(t, f.s.ws.IssueWorktree(7), "ready")
	f.add(githubtest.Labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.s.resync(ctx)
	if err := f.s.reconcile(ctx, 8); err != nil {
		t.Fatal(err)
	}
	f.s.mu.Lock()
	fresh, status := f.s.running[8], shown(f.s, 8)
	f.s.mu.Unlock()
	if fresh == nil || fresh.Kind != decide.ActImplement.String() {
		t.Fatalf("fresh issue did not start while the planner was running: %s (%s)", status.Action, status.Reason)
	}
}

// Reject runtime-only places for suspended work and refusing the suspended
// implementation admission when the cap is otherwise full.
func TestImplementationCapRestoresSuspendedPlace(t *testing.T) {
	h := &scriptedReviewer{results: []string{capMetResult()}, scripts: []string{holdChild}}
	f, ctx := implementationCapFixture(t, 1, h)
	workCtx, stopWork := f.s.workContext(ctx)
	t.Cleanup(stopWork)
	if err := f.s.reconcile(workCtx, 7); err != nil {
		t.Fatal(err)
	}
	work := f.s.ws.IssueWorktree(7)
	waitSwitchMarker(t, work, "ready")
	f.s.Drain()
	releaseSwitchChild(t, work)
	f.s.inflight.Wait()
	if d := f.document(); d.Suspended == nil {
		t.Fatal("the drain did not save the finished implementation")
	}
	f.add(githubtest.Prioritised(githubtest.Labelled(5, issue.LabelTask, issue.LabelNoPlan), "p1"))
	f.restartReplan()
	f.s.setSlots(1)
	f.s.resync(ctx)
	if err := f.s.reconcile(ctx, 5); err != nil {
		t.Fatal(err)
	}
	f.requireCapWait(5, 1)
	f.listCapPR(11)
	f.s.resync(ctx)
	// With a free slot, the suspended implementation takes its pass before
	// the older, higher-priority fresh implementation after restart.
	if got := f.stepCapQueue(ctx); got != 7 {
		t.Fatalf("first pass after restart = #%d, want suspended #7", got)
	}
	f.s.inflight.Wait()
	if last := f.document().Ledger.Last(); last == nil || last.Outcome != ledger.OutcomeMet || len(h.specs) != 1 {
		t.Fatalf("the full cap held the suspended implementation or its turn ran again: %+v, launches %d", last, len(h.specs))
	}
	if err := f.s.reconcile(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if st := f.state().Issue.State; st != "closed" || len(h.specs) != 1 {
		t.Fatalf("after the resumed job the issue is %s with %d launches, want closed after one", st, len(h.specs))
	}
}

// Reject deriving progress before settling the failed implementation's place.
func TestFreshImplementationRetryLosesInFlightRank(t *testing.T) {
	f, ctx := implementationCapFixture(t, 1, &scriptedReviewer{})
	o, err := f.s.reader.Read(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.start(ctx, o, decide.Action{Kind: decide.ActImplement}, "implement", func(context.Context, *attempt.Job) error {
		return fmt.Errorf("implementation failed before delivery")
	}); err != nil {
		t.Fatal(err)
	}
	f.s.inflight.Wait()
	if got := f.s.ranks.Of(7).Progress; got != backlog.InFlight {
		t.Fatalf("implementation did not take its in-flight rank: %v", got)
	}

	f.s.setSlots(0)
	if err := f.s.reconcile(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if got := f.s.ranks.Of(7).Progress; got != backlog.ReadyToImplement || !f.s.waitsForSlot(7) {
		t.Fatalf("fresh retry progress = %v, slot wait = %t, want ready and waiting", got, f.s.waitsForSlot(7))
	}
}

// Reject losing persisted delivery places until their first reconcile after
// restart, including a finished branch whose PR creation was interrupted.
func TestImplementationCapRestoresDeliveryPlace(t *testing.T) {
	for _, pending := range []bool{false, true} {
		name := "finished branch"
		if pending {
			name = "pending push"
		}
		t.Run(name, func(t *testing.T) {
			f, ctx := implementationCapFixture(t, 1, &scriptedReviewer{})
			f.add(githubtest.Labelled(8, issue.LabelTask, issue.LabelNoPlan))
			head := f.repo.Commit(issue.BranchName(7), map[string]string{"change.txt": "change\n"}, "change")
			f.seed(func(d *issue.Document) {
				d.Ledger.Attempts = []ledger.Attempt{decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead(head))}
				if pending {
					d.Ledger.Attempts[0].Outcome = ledger.OutcomePushing
					d.Push = &issue.PendingPush{End: 1, Outcome: ledger.OutcomeDone}
				}
			})
			f.restartReplan()
			f.s.resync(ctx)
			if err := f.s.reconcile(ctx, 8); err != nil {
				t.Fatal(err)
			}
			f.requireCapWait(8, 1)
			f.must()
			if pr := f.state().PR; pr == nil || pr.Head.SHA != head {
				t.Fatalf("PR = %+v, want a PR at recovered head %s", pr, head)
			}
		})
	}
}

// Reject applying the cap to p0 or exempting a running p0 from the count.
func TestImplementationCapLetsP0StartAndCountsIt(t *testing.T) {
	h := &scriptedReviewer{results: []string{capMetResult()}, scripts: []string{holdChild}}
	f, ctx := implementationCapFixture(t, 1, h)
	f.listCapPR(11)
	f.add(githubtest.Labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.edit(func(st *githubtest.State) { st.Issue.FieldValues = githubtest.PriorityValue("p0") })
	f.s.resync(ctx)
	if err := f.s.reconcile(ctx, 7); err != nil {
		t.Fatal(err)
	}
	waitSwitchMarker(t, f.s.ws.IssueWorktree(7), "ready")
	if err := f.s.reconcile(ctx, 8); err != nil {
		t.Fatal(err)
	}
	f.requireCapWait(8, 2)
}

// Reject reserving places for suspended implementations that are held or
// blocked on a prerequisite when Kindling restarts.
func TestImplementationCapSkipsHeldOrBlockedSuspension(t *testing.T) {
	for _, name := range []string{"held", "blocked"} {
		t.Run(name, func(t *testing.T) {
			h := &scriptedReviewer{results: []string{capMetResult()}, scripts: []string{holdChild}}
			f, ctx := implementationCapFixture(t, 1, h)
			f.seed(func(d *issue.Document) { d.Suspended = &issue.SuspendedJob{Kind: decide.ActImplement.String()} })
			f.add(githubtest.Labelled(8, issue.LabelTask, issue.LabelNoPlan))
			if name == "held" {
				f.edit(func(st *githubtest.State) {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
				})
			} else {
				f.add(githubtest.Labelled(11))
				f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{7: {11}} })
			}
			f.restartReplan()
			f.s.resync(ctx)
			if err := f.s.reconcile(ctx, 8); err != nil {
				t.Fatal(err)
			}
			waitSwitchMarker(t, f.s.ws.IssueWorktree(8), "ready")
		})
	}
}

// Reject relying only on reconciled pull requests or on first-sync completion
// for the cap, leaving a disproved count in place, and replacing a known entry
// with less specific information from the list. Reject keeping a deselected
// pull request in the cap or merge order, even when a pass is still in flight,
// and failing to count the pull request again when its issue is reselected.
func TestResyncCountsOpenPullRequestsBeforeTheirPass(t *testing.T) {
	const ordinaryPath = "docs/change.md"
	setup := func(t *testing.T, path string) *fixture {
		t.Helper()
		f := priorityFixture(t, issue.LabelTask, issue.LabelNoPlan)
		f.s.config().Limits.OpenPRs = 1
		f.s.setSlots(0)
		f.add(githubtest.Labelled(12, issue.LabelTask, issue.LabelNoPlan))
		head := f.repo.Commit(issue.BranchName(12), map[string]string{path: "change\n"}, "change")
		pr := githubtest.OpenPR(head, true)
		pr.Number, pr.Base.Ref, pr.Head.Ref = 82, "main", issue.BranchName(12)
		f.edit(func(st *githubtest.State) {
			st.OtherPRs = []github.PR{*pr}
			st.CIStatus = "in_progress"
		})
		return f
	}
	holdPR := func(st *githubtest.State) {
		st.OtherPRs[0].Labels = []github.Label{{Name: issue.LabelActionNeeded}}
	}
	skipPRIssue := func(f *fixture, skip bool) {
		f.edit(func(st *githubtest.State) {
			other := st.Others[12]
			if skip {
				other.Issue.Labels = append(other.Issue.Labels, github.Label{Name: "kindling/skip"})
			} else {
				other.Issue.Labels = slices.DeleteFunc(other.Issue.Labels, func(label github.Label) bool {
					return label.Name == "kindling/skip"
				})
			}
			st.Others[12] = other
		})
	}
	checkTask := func(t *testing.T, f *fixture, capped bool) {
		t.Helper()
		if f.s.board.Capped(7) != capped || f.s.waitsForSlot(7) == capped {
			t.Fatalf("issue #7 capped = %t, waiting for a slot = %t, want %t and %t",
				f.s.board.Capped(7), f.s.waitsForSlot(7), capped, !capped)
		}
	}

	t.Run("task pass finishes first", func(t *testing.T) {
		f := setup(t, ordinaryPath)
		f.s.resync(t.Context())
		f.must()
		checkTask(t, f, true)
	})
	t.Run("pull request issue joins a later resync", func(t *testing.T) {
		f := setup(t, ordinaryPath)
		f.edit(func(st *githubtest.State) { st.Unlisted = map[int]bool{12: true} })
		f.s.resync(t.Context())
		if f.s.poll.selected[12] {
			t.Fatal("the unlisted issue was selected on the first resync")
		}
		f.s.reconciled(7)
		if !f.s.snapshot().Synced {
			t.Fatal("first sync is still pending")
		}
		f.edit(func(st *githubtest.State) { delete(st.Unlisted, 12) })
		f.s.resync(t.Context())
		f.must()
		checkTask(t, f, true)
	})
	t.Run("pull request read fails", func(t *testing.T) {
		f := setup(t, ordinaryPath)
		f.s.resync(t.Context())
		f.edit(func(st *githubtest.State) { st.FailOn = "GET pulls/82" })
		if err := f.s.reconcile(t.Context(), 12); err == nil || f.state().FailOn != "" {
			t.Fatalf("pull request pass error = %v, want injected failure", err)
		}
		f.s.reconciled(12)
		f.s.reconciled(7)
		if !f.s.snapshot().Synced {
			t.Fatal("first sync is still pending")
		}
		f.must()
		checkTask(t, f, true)
	})
	t.Run("hold discovered by pull request pass", func(t *testing.T) {
		f := setup(t, ordinaryPath)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		f.s.resync(ctx)
		// The pull request gets the first pass. Complete the task's pass first
		// to check that it still counts the listed pull request.
		for _, want := range []int{12, 7} {
			if got, ok := f.s.sched.Next(ctx); !ok || got != want {
				t.Fatalf("dequeued issue #%d, want #%d", got, want)
			}
		}
		if err := f.reconcileQueued(ctx, 7); err != nil {
			t.Fatal(err)
		}
		checkTask(t, f, true)
		if f.s.queueLen() != 0 {
			t.Fatal("the capped issue was already requeued")
		}
		f.edit(holdPR)
		if err := f.reconcileQueued(ctx, 12); err != nil {
			t.Fatal(err)
		}
		if got, ok := f.s.sched.Next(ctx); !ok || got != 7 {
			t.Fatalf("after the hold dequeued issue #%d, want #7", got)
		}
		if err := f.reconcileQueued(ctx, 7); err != nil {
			t.Fatal(err)
		}
		checkTask(t, f, false)
	})
	t.Run("hold already listed", func(t *testing.T) {
		f := setup(t, ordinaryPath)
		f.edit(holdPR)
		f.s.resync(t.Context())
		f.must()
		checkTask(t, f, false)
	})
	t.Run("refresh keeps the observed entry", func(t *testing.T) {
		// The changed path makes this a pull request the maintainer approves.
		f := setup(t, "kindling/change.md")
		f.s.resync(t.Context())
		if err := f.s.reconcile(t.Context(), 12); err != nil {
			t.Fatal(err)
		}
		if entry, ok := f.s.board.Entry(12); !ok || entry.Owned {
			t.Fatalf("pull request pass recorded lane entry %+v, want an unowned entry", entry)
		}
		f.s.resync(t.Context())
		f.must()
		checkTask(t, f, false)
	})
	t.Run("deselection frees capacity until reselection", func(t *testing.T) {
		f := setup(t, ordinaryPath)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		reconcileNext := func(want int) {
			t.Helper()
			got, ok := f.s.sched.Next(ctx)
			if !ok || got != want {
				t.Fatalf("dequeued issue #%d, want #%d", got, want)
			}
			if err := f.reconcileQueued(ctx, got); err != nil {
				t.Fatal(err)
			}
		}
		f.s.resync(ctx)
		reconcileNext(12)
		reconcileNext(7)
		checkTask(t, f, true)

		skipPRIssue(f, true)
		f.s.resync(ctx)
		reconcileNext(7)
		checkTask(t, f, false)

		skipPRIssue(f, false)
		f.s.resync(ctx)
		f.must()
		checkTask(t, f, true)
	})
	t.Run("deselection clears the merge order", func(t *testing.T) {
		f := setup(t, ordinaryPath)
		f.s.resync(t.Context())
		older := lanePR(12)
		newer := lanePR(7, func(o *observe.Observation) { o.PR.Number = 83 })
		f.s.noteLane(&older)
		f.s.noteLane(&newer)
		if newer.Place.Ahead != 82 || newer.Place.OpenPRs != 1 {
			t.Fatalf("PR #83 has PR #%d ahead and %d other open PRs, want #82 and 1", newer.Place.Ahead, newer.Place.OpenPRs)
		}

		skipPRIssue(f, true)
		f.s.resync(t.Context())
		f.s.noteLane(&newer)
		if newer.Place.Ahead != 0 || newer.Place.OpenPRs != 0 {
			t.Fatalf("after deselection, PR #83 has laneAhead = %d and openPRs = %d, want both 0", newer.Place.Ahead, newer.Place.OpenPRs)
		}
		t.Run("pass in flight cannot restore the entry", func(t *testing.T) {
			f.s.noteLane(&older)
			f.s.noteLane(&newer)
			if newer.Place.Ahead != 0 || newer.Place.OpenPRs != 0 {
				t.Fatalf("after the late pass, PR #83 has laneAhead = %d and openPRs = %d, want both 0", newer.Place.Ahead, newer.Place.OpenPRs)
			}
		})
	})
}

// Reject leaving the other pull requests to the next resync after a merge: each
// waits poll_interval to rebase onto the new default branch, and an issue held
// by the cap waits to start. Reject leaving the merged issue out too: nothing
// about it changes that a resync reads, so its closing waits for the sweep.
// Reject keeping a merged pull request as a possible overlap until the next resync.
func TestAMergeRequeuesTheMergedIssueAndTheOtherPullRequests(t *testing.T) {
	f := newFixture(t)
	f.s.config().Self = config.Self{}
	f.approvedPR(write(t, "docs/a.md"))
	v := f.s.viewLocked()
	f.s.board.Resync(v, lane.Listing{Open: map[int]*github.PR{7: f.state().PR}})
	f.s.board.Note(v, lane.Sighting{Issue: 8, Open: true, Entry: lane.Entry{PR: 78, Owned: true}})
	f.s.board.Note(v, lane.Sighting{Issue: 9, Open: true, Entry: lane.Entry{PR: 79}})
	f.s.board.MarkCapped(10)

	f.must()

	if !githubtest.MergeRequested(f.state()) {
		t.Fatalf("writes = %q", f.state().Writes)
	}
	var queued []int
	for f.s.queueLen() > 0 {
		n, _ := f.s.sched.Next(context.Background())
		f.s.sched.Done(n)
		queued = append(queued, n)
	}
	slices.Sort(queued)
	if fmt.Sprint(queued) != "[7 8 9 10]" {
		t.Errorf("queued %v after the merge, want [7 8 9 10]", queued)
	}
	if _, ok := f.s.board.Entry(7); ok {
		t.Error("the merged pull request is still in the lane")
	}
	if f.s.board.Listed(7) != nil {
		t.Error("the merged pull request is still in the listing")
	}
}
