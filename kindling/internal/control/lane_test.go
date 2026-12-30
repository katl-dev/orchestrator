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
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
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
func lanePR(n int, edit ...func(*Observation)) Observation {
	o := Observation{
		Facts: Facts{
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

func upToDate(o *Observation)           { o.Behind = false }
func ciRunning(o *Observation)          { o.CI = issue.CIPending }
func ciFailing(o *Observation)          { o.CI = issue.CIFailure }
func conflicting(o *Observation)        { o.Conflict = true }
func maintainers(o *Observation)        { o.Own = []string{"kindling/main.go"} }
func maintainerApproves(o *Observation) { o.MaintainerApproved = true }

func holdIssue(o *Observation) { o.Issue.Labels = []github.Label{{Name: issue.LabelActionNeeded}} }

func rejectedReview(o *Observation) {
	o.Review = &issue.Review{Head: o.PR.Head.SHA, Verdict: ledger.OutcomeChanges}
}
func unreviewed(o *Observation) { o.Review = nil }

func rewriteLaneHead(o *Observation) {
	o.PR.Head.SHA = "h2"
	o.Ledger = ledger.Ledger{Attempts: []ledger.Attempt{
		implemented("h", 1),
		doneRow(config.RoleResolver, withFrom("h"), withHead("h2")),
	}}
}

func prerequisiteOutcome(blocker int, row ledger.Attempt) func(*Observation) {
	return func(o *Observation) {
		o.BlockedBy = []int{blocker}
		a := row
		a.Blockers = []int{blocker}
		o.Ledger.Attempts = []ledger.Attempt{a}
	}
}

var waitsOnPrerequisite = prerequisiteOutcome(5, kindlingRow(ledger.OutcomeLinked))

// bareKindling is a loop with no configuration, for what needs only the board.
func bareKindling() *Kindling { return &Kindling{cfg: holding(&config.Config{})} }

// decideInLane has every pull request reconcile once, as a resync does, then decides
// the one asked about.
func decideInLane(s *Kindling, limits config.Limits, subject int, all ...Observation) Action {
	var decided Action
	for _, o := range all {
		s.noteLane(&o)
	}
	for _, o := range all {
		s.noteLane(&o)
		if o.Issue.Number == subject {
			decided = derive(o, limits)
		}
	}
	return decided
}

// Reject rebasing every approved, green pull request behind the default branch
// at once, which sends each through CI and merges only one of them.
func TestOnlyTheHeadOfTheLaneRebases(t *testing.T) {
	for _, subject := range []int{3, 5} {
		s := bareKindling()
		act := decideInLane(s, testLimits, subject, lanePR(5), lanePR(3))
		switch {
		case subject == 3 && act.Kind != ActRebase:
			t.Errorf("the better ranked PR: %v (%s), want rebase", act.Kind, act.Reason)
		case subject == 5 && (act.Kind != ActWait || !strings.Contains(act.Reason, "PR #73")):
			t.Errorf("the other PR: %v (%s), want a wait naming PR #73", act.Kind, act.Reason)
		}
	}
}

// Reject keeping a blocked pull request at the head of the lane or counting it
// against the open pull request cap, which would stop its prerequisite starting.
func TestBlockedPullRequestLetsItsPrerequisiteRebase(t *testing.T) {
	s := bareKindling()
	waiting, prerequisite := lanePR(3, waitsOnPrerequisite), lanePR(5)
	if act := decideInLane(s, testLimits, 5, waiting, prerequisite); act.Kind != ActRebase {
		t.Errorf("prerequisite PR: %v (%s), want rebase", act.Kind, act.Reason)
	}
	if act := decideInLane(s, testLimits, 3, waiting, prerequisite); act.Kind != ActWait || !strings.Contains(act.Reason, "blocked by #5") {
		t.Errorf("blocked PR: %v (%s), want a wait naming issue #5", act.Kind, act.Reason)
	}
	s.noteLane(&prerequisite)
	if prerequisite.Place.OpenPRs != 0 {
		t.Errorf("openPRs = %d, want 0: a PR waiting on a prerequisite does not use the cap", prerequisite.Place.OpenPRs)
	}
}

// Reject excluding a pull request just because it linked a prerequisite that
// has since closed.
func TestPullRequestWithClosedPrerequisiteKeepsItsLanePlace(t *testing.T) {
	first := lanePR(3, waitsOnPrerequisite)
	first.BlockedBy = nil
	if act := decideInLane(bareKindling(), testLimits, 5, first, lanePR(5)); act.Kind != ActWait || !strings.Contains(act.Reason, "PR #73") {
		t.Errorf("newer PR: %v (%s), want a wait behind PR #73", act.Kind, act.Reason)
	}
}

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
			o, err := f.s.observe(context.Background(), 7)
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
	s.awaitFirstSyncLocked([]github.Issue{{Number: 3}, {Number: 5}})
	s.mu.Unlock()

	o := lanePR(5)
	s.noteLane(&o)
	if act := derive(o, testLimits); act.Kind != ActWait {
		t.Errorf("before every issue is seen: %v (%s), want wait", act.Kind, act.Reason)
	}

	s.reconciled(3)
	s.reconciled(5)
	o = lanePR(5)
	s.noteLane(&o)
	if act := derive(o, testLimits); act.Kind != ActRebase {
		t.Errorf("once every issue is seen: %v (%s), want rebase", act.Kind, act.Reason)
	}
}

// Reject letting a pull request whose CI is pending after its rebase, or one
// a recheck still has to carry the review over to, leave the lane, which lets
// the next one start its own rebase.
func TestTheLaneHoldsAPullRequestAwaitingCI(t *testing.T) {
	for name, head := range map[string]Observation{
		"CI pending":               lanePR(3, upToDate, ciRunning),
		"review not yet rechecked": lanePR(3, upToDate, ciRunning, rewriteLaneHead),
	} {
		t.Run(name, func(t *testing.T) {
			act := decideInLane(bareKindling(), testLimits, 5, lanePR(5), head)
			if act.Kind != ActWait || !strings.Contains(act.Reason, "PR #73") {
				t.Errorf("%v (%s), want a wait behind PR #73", act.Kind, act.Reason)
			}
		})
	}
}

// Reject letting a pull request that kindling would not merge, or that cannot
// merge, block the others, however well it ranks.
func TestAPullRequestOutsideTheLaneNeverBlocks(t *testing.T) {
	for name, edit := range map[string]func(*Observation){
		"left to the maintainer": maintainers,
		"held by issue label":    holdIssue,
		"held by pull request label": func(o *Observation) {
			o.PR.Labels = []github.Label{{Name: issue.LabelActionNeeded}}
		},
		"waiting on a prerequisite": prerequisiteOutcome(5, kindlingRow(ledger.OutcomeLinked)),
		"conflicting":               conflicting,
		"CI failed":                 ciFailing,
		"changes requested":         rejectedReview,
		"not reviewed":              unreviewed,
		// Recovery owes a full review even when an earlier approval exists.
		"recovery on reviewed head": func(o *Observation) {
			o.Rereview = true
		},
		"recovery on rebased head": func(o *Observation) {
			ciRunning(o)
			rewriteLaneHead(o)
			o.Rereview = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			first := lanePR(3, upToDate, edit)
			if act := decideInLane(bareKindling(), testLimits, 5, first, lanePR(5)); act.Kind != ActRebase {
				t.Errorf("%v (%s), want rebase", act.Kind, act.Reason)
			}
		})
	}
}

// A pull request outside the lane rebases as before, whatever the lane holds.
func TestAMaintainerMergedPullRequestIsStillRebased(t *testing.T) {
	if act := decideInLane(bareKindling(), testLimits, 5, lanePR(3), lanePR(5, maintainers)); act.Kind != ActRebase {
		t.Errorf("%v (%s), want the rebase it always had", act.Kind, act.Reason)
	}
	o := lanePR(5, maintainers)
	s := bareKindling()
	s.noteLane(&o)
	if o.Place.Ahead != 0 {
		t.Errorf("laneAhead = %d for a pull request outside the lane", o.Place.Ahead)
	}
}

// Reject starting a first implementation at the cap, and capping anything but
// that: a p0, planning and work on an issue that has a pull request. Pull
// requests the maintainer merges, and held ones, do not count.
func TestOpenPullRequestCap(t *testing.T) {
	limits := testLimits
	limits.OpenPRs = 2
	withOpen := func(prs ...Observation) *Kindling {
		s := bareKindling()
		for _, o := range prs {
			s.noteLane(&o)
		}
		return s
	}
	decide := func(s *Kindling, o Observation) Action {
		s.noteLane(&o)
		return derive(o, limits)
	}
	fresh := Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce}}}
	two := []Observation{lanePR(11), lanePR(12)}

	t.Run("an issue without a pull request starts below the cap", func(t *testing.T) {
		if act := decide(withOpen(two[0]), fresh); act.Kind != ActImplement {
			t.Errorf("%v (%s), want implement", act.Kind, act.Reason)
		}
	})
	t.Run("and waits at it, saying why", func(t *testing.T) {
		act := decide(withOpen(two...), fresh)
		if act.Kind != ActWait || !strings.Contains(act.Reason, "limits.open_prs is 2") || !strings.Contains(act.Reason, "2 open") {
			t.Errorf("%v (%s), want a wait naming the cap and the count", act.Kind, act.Reason)
		}
	})
	t.Run("a pull request the maintainer merges does not count", func(t *testing.T) {
		if act := decide(withOpen(two[0], lanePR(12, maintainers), lanePR(13, maintainers)), fresh); act.Kind != ActImplement {
			t.Errorf("%v (%s), want implement", act.Kind, act.Reason)
		}
	})
	t.Run("a held pull request does not count", func(t *testing.T) {
		if act := decide(withOpen(two[0], lanePR(12, holdIssue)), fresh); act.Kind != ActImplement {
			t.Errorf("%v (%s), want implement", act.Kind, act.Reason)
		}
	})
	// Reject capping a prerequisite because its dependants are waiting on it,
	// or exempting a pull request based on blockers alone.
	for _, tc := range []struct {
		name string
		cap  int
		row  ledger.Attempt
		want ActionKind
	}{
		{"one linked prerequisite wait", 1, kindlingRow(ledger.OutcomeLinked), ActImplement},
		{"two linked prerequisite waits", 2, kindlingRow(ledger.OutcomeLinked), ActImplement},
		{"a deferred prerequisite wait", 1, kindlingRow(ledger.OutcomeDeferred), ActImplement},
		{"a blocker without a waiting outcome", 1, doneRow(ledger.RoleKindling), ActWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := limits
			limits.OpenPRs = tc.cap
			var prs []Observation
			for i := range tc.cap {
				prs = append(prs, lanePR(11+i, prerequisiteOutcome(fresh.Issue.Number, tc.row)))
			}
			s := withOpen(prs...)
			o := fresh
			s.noteLane(&o)
			act := derive(o, limits)
			if act.Kind != tc.want || tc.want == ActWait && !strings.Contains(act.Reason, "limits.open_prs is 1") {
				t.Errorf("%v (%s), want %v", act.Kind, act.Reason, tc.want)
			}
		})
	}
	t.Run("an issue with a pull request is worked at the cap", func(t *testing.T) {
		failing := lanePR(7, ciFailing)
		failing.Plan = inForce
		if act := decide(withOpen(two...), failing); act.Kind != ActRebase {
			t.Errorf("%v (%s), want rebase: a failed head that is behind rebases first, and a rebase opens no pull request", act.Kind, act.Reason)
		}
	})
	t.Run("a p0 is exempt", func(t *testing.T) {
		urgent := Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: githubtest.Prioritised(openIssue(), "p0"), Plan: inForce}}}
		if act := decide(withOpen(two...), urgent); act.Kind != ActImplement {
			t.Errorf("%v (%s), want implement", act.Kind, act.Reason)
		}
	})
	t.Run("planning is not held", func(t *testing.T) {
		if act := decide(withOpen(two...), Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue()}}}); act.Kind != ActPlan {
			t.Errorf("%v (%s), want plan", act.Kind, act.Reason)
		}
	})
	t.Run("zero is no cap", func(t *testing.T) {
		s := withOpen(two...)
		o := fresh
		s.noteLane(&o)
		if act := derive(o, testLimits); act.Kind != ActImplement {
			t.Errorf("%v (%s), want implement", act.Kind, act.Reason)
		}
	})
}

// Reject holding replans, saved sessions or triage, and applying the limit
// when either setting is disabled.
func TestPlannedAheadExemptions(t *testing.T) {
	limits := testLimits
	limits.OpenPRs, limits.PlannedAhead = 1, 1
	for _, tt := range []struct {
		name string
		edit func(*Observation, *config.Limits)
		want ActionKind
	}{
		{"ordinary first plan", func(*Observation, *config.Limits) {}, ActWait},
		{"replan with PR", func(o *Observation, _ *config.Limits) {
			o.PR = githubtest.OpenPR("head", true)
			o.Replan = &ledger.Attempt{Triage: &ledger.Triage{Action: ledger.TriageRedo}}
		}, ActPlan},
		{"replan without PR", func(o *Observation, _ *config.Limits) {
			o.Replan = &ledger.Attempt{Triage: &ledger.Triage{Action: ledger.TriageRedo}}
		}, ActPlan},
		{"saved plan", func(o *Observation, _ *config.Limits) {
			o.Suspended = &issue.SuspendedJob{Kind: ActPlan.String()}
		}, ActPlan},
		{"plan before triage", func(o *Observation, _ *config.Limits) {
			o.Ledger.Attempts = []ledger.Attempt{handoverStop("design")}
		}, ActPlanStop},
		{"triage after planner budget", func(o *Observation, limits *config.Limits) {
			limits.Attempts = 1
			o.Ledger.Attempts = []ledger.Attempt{failedRow(config.RolePlanner, "")}
		}, ActTriage},
		{"zero planning limit", func(_ *Observation, limits *config.Limits) { limits.PlannedAhead = 0 }, ActPlan},
		{"zero pull request cap", func(_ *Observation, limits *config.Limits) { limits.OpenPRs = 0 }, ActPlan},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue()}, Place: lane.Place{OpenPRs: 1, Ready: 1, Unsettled: true}}}
			limits := limits
			tt.edit(&o, &limits)
			if act := derive(o, limits); act.Kind != tt.want {
				t.Errorf("next = %s (%s), want %s", act.Kind, act.Reason, tt.want)
			}
		})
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
	f.add(labelled(n, issue.LabelTask))
	head := f.repo.Commit(issue.BranchName(n), map[string]string{"change.txt": "change\n"}, "change")
	pr := githubtest.OpenPR(head, true)
	pr.Number, pr.Base.Ref, pr.Head.Ref = 70+n, "main", issue.BranchName(n)
	f.edit(func(st *githubtest.State) { st.OtherPRs = append(st.OtherPRs, *pr) })
}

func (f *fixture) requireCapWait(n, count int) {
	f.t.Helper()
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	st := f.s.status[n]
	if f.s.running[n] != nil || !f.s.board.Capped(n) || f.s.waitsForSlot(n) || st.Action != ActWait.String() ||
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
	return mustTemplated(author.ImplementerResult{Status: ledger.OutcomeMet, Met: author.MetClaim{
		Account: "The default branch already contains the change.", Refs: []string{"a.txt"},
	}})
}

func (f *fixture) requirePlanWait(n, count int) {
	f.t.Helper()
	st := f.s.status[n]
	if st.Action != ActWait.String() || !strings.Contains(st.Reason, "limits.planned_ahead is 1") ||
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
	f.add(labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.add(labelled(9, issue.LabelTask))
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
	h := &scriptedReviewer{results: []string{planResult(t)}}
	f, ctx := implementationCapFixture(t, 1, h)
	cfg := f.s.config()
	f.s.setSlots(0)
	cfg.Limits.PlannedAhead = 1
	cfg.Self = config.Self{}
	cfg.Roles[config.RolePlanner] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.approvedPR(write(t, "docs/merge.md"))
	f.add(labelled(8, issue.LabelTask))
	f.add(labelled(9, issue.LabelTask, issue.LabelNoPlan))
	f.syncPlanningQueue(ctx)
	if err := f.s.reconcile(ctx, 8); err != nil {
		t.Fatal(err)
	}
	f.requirePlanWait(8, 1)

	f.edit(func(st *githubtest.State) { st.CIStatus = "completed" })
	f.must()
	if !githubtest.MergeRequested(f.state()) {
		t.Fatalf("pull request did not merge: %+v", f.s.status[7])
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
	if n := f.stepCapQueue(ctx); n != 8 {
		t.Fatalf("next queued issue after merge = #%d, want #8", n)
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
			f.add(labelled(8, issue.LabelTask))
			f.add(labelled(10))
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
			if st := f.s.status[8]; st.Action != ActPlan.String() || !f.s.waitsForSlot(8) {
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
	f.add(labelled(8, issue.LabelTask, issue.LabelActionNeeded))
	f.s.resync(ctx)

	if n := f.stepCapQueue(ctx); n != 7 {
		t.Fatalf("first pass = #%d, want #7", n)
	}
	f.s.reconciled(7)
	f.requirePlanWait(7, 0)
	if st := f.s.status[7]; !strings.Contains(st.Reason, "first pass over ready issues") {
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
	f.add(labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.s.resync(ctx)
	var observations []Observation
	var actions []Action
	for _, n := range []int{7, 8} {
		o, err := f.s.observe(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		f.s.noteLane(&o)
		act := deriveUnder(f.s, o, f.s.config().Limits)
		if act.Kind != ActImplement {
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
	f.add(labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.add(labelled(9, issue.LabelTask, issue.LabelNoPlan))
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
	f.add(labelled(8, issue.LabelTask, issue.LabelNoPlan))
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
	f.add(labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.add(labelled(9, issue.LabelTask, issue.LabelNoPlan))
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
	f.add(labelled(12))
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
		triageResult(t, ledger.TriageChange, ledger.PrClose), planResult(t), capMetResult(),
	}, "", holdChild, holdChild)
	f.s.setSlots(4)
	f.s.config().Limits.OpenPRs = 1
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelTask})
	})
	f.seedReplan(ledger.OutcomeDesign, attemptRow(""))
	f.replanStep(ActTriage)
	f.replanStep(ActUnblock)
	if f.state().PR.State != "closed" || branchPushed(f) {
		t.Fatal("triage did not close the PR and delete its branch")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(func() {
		cancel()
		f.s.inflight.Wait()
	})
	if next := f.next(); next.Kind != ActPlan {
		t.Fatalf("next = %s (%s), want replacement plan", next.Kind, next.Reason)
	}
	if err := f.s.reconcile(ctx, 7); err != nil {
		t.Fatal(err)
	}
	waitSwitchMarker(t, f.s.ws.IssueWorktree(7), "ready")
	f.add(labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.s.resync(ctx)
	if err := f.s.reconcile(ctx, 8); err != nil {
		t.Fatal(err)
	}
	f.s.mu.Lock()
	fresh, status := f.s.running[8], f.s.status[8]
	f.s.mu.Unlock()
	if fresh == nil || fresh.Kind != ActImplement.String() {
		t.Fatalf("fresh issue did not start while the planner was running: %s (%s)", status.Action, status.Reason)
	}
}

// Reject runtime-only places for suspended work and refusing the suspended
// implementation admission when the cap is otherwise full.
func TestImplementationCapRestoresSuspendedPlace(t *testing.T) {
	resumed := strings.NewReplacer("ready", "resumed", "release", "release-resumed").Replace(holdChild)
	h := &scriptedReviewer{results: []string{capMetResult(), capMetResult()}, scripts: []string{holdChild, resumed}}
	f, ctx := implementationCapFixture(t, 1, h)
	if err := f.s.reconcile(ctx, 7); err != nil {
		t.Fatal(err)
	}
	work := f.s.ws.IssueWorktree(7)
	waitSwitchMarker(t, work, "ready")
	f.s.drainForSwitch()
	releaseSwitchChild(t, work)
	f.s.inflight.Wait()
	if d := f.document(); d.Suspended == nil {
		t.Fatal("the switch did not save the running implementation")
	}
	f.add(labelled(8, issue.LabelTask, issue.LabelNoPlan))
	f.restartReplan()
	f.s.resync(ctx)
	if err := f.s.reconcile(ctx, 8); err != nil {
		t.Fatal(err)
	}
	f.requireCapWait(8, 1)
	f.listCapPR(11)
	f.s.resync(ctx)
	if err := f.s.reconcile(ctx, 7); err != nil {
		t.Fatal(err)
	}
	waitSwitchMarker(t, work, "resumed")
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
			f.add(labelled(8, issue.LabelTask, issue.LabelNoPlan))
			head := f.repo.Commit(issue.BranchName(7), map[string]string{"change.txt": "change\n"}, "change")
			f.seed(func(d *issue.Document) {
				d.Ledger.Attempts = []ledger.Attempt{doneRow(config.RoleImplementer, withHead(head))}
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
	f.add(labelled(8, issue.LabelTask, issue.LabelNoPlan))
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
			f.seed(func(d *issue.Document) { d.Suspended = &issue.SuspendedJob{Kind: ActImplement.String()} })
			f.add(labelled(8, issue.LabelTask, issue.LabelNoPlan))
			if name == "held" {
				f.edit(func(st *githubtest.State) {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
				})
			} else {
				f.add(labelled(11))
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
		f.add(labelled(12, issue.LabelTask, issue.LabelNoPlan))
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
		if f.s.selected[12] {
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
		// Both observations start, then the task completes first.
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
		newer := lanePR(7, func(o *Observation) { o.PR.Number = 83 })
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
	f.s.board.Resync(lane.Listing{Open: map[int]*github.PR{7: f.state().PR}})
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

// A change to kindling that a trusted login approved is one kindling merges, so
// it takes its place in the lane and counts against the cap. Treating every
// such pull request as the maintainer's would let it rebase beside the lane's
// head and let a new implementation start at the cap.
func TestAnApprovedChangeToKindlingJoinsTheLaneAndTheCap(t *testing.T) {
	approved := lanePR(3, maintainers, maintainerApproves)
	if act := decideInLane(bareKindling(), testLimits, 5, approved, lanePR(5)); act.Kind != ActWait || !strings.Contains(act.Reason, "PR #73") {
		t.Errorf("the other PR: %v (%s), want a wait behind PR #73", act.Kind, act.Reason)
	}
	// While approval is pending it stays outside, as before.
	pending := lanePR(3, maintainers)
	if act := decideInLane(bareKindling(), testLimits, 5, pending, lanePR(5)); act.Kind != ActRebase {
		t.Errorf("behind a change awaiting approval: %v (%s), want rebase", act.Kind, act.Reason)
	}

	limits := testLimits
	limits.OpenPRs = 2
	s := bareKindling()
	for _, o := range []Observation{lanePR(11), lanePR(12, maintainers, maintainerApproves)} {
		s.noteLane(&o)
	}
	fresh := Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce}}}
	s.noteLane(&fresh)
	if act := derive(fresh, limits); act.Kind != ActWait || !strings.Contains(act.Reason, "2 open") {
		t.Errorf("at the cap with an approved self-change: %v (%s), want a wait", act.Kind, act.Reason)
	}
}
