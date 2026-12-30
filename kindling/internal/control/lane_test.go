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
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/sched"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// lanePR is issue n's approved, green pull request, behind the default branch,
// whose number is 70+n. Lower issue numbers rank first.
func lanePR(n int, edit ...func(*observed)) observed {
	o := observed{
		Snapshot: issue.Snapshot{
			Issue:  github.Issue{Number: n, State: "open"},
			PR:     &github.PR{Number: 70 + n, State: "open"},
			CI:     issue.CISuccess,
			Review: &issue.Review{Head: "h", Verdict: ledger.OutcomeApprove},
		},
		behind: true,
	}
	o.PR.Head.SHA = "h"
	for _, e := range edit {
		e(&o)
	}
	return o
}

func upToDate(o *observed)           { o.behind = false }
func ciRunning(o *observed)          { o.CI = issue.CIPending }
func ciFailing(o *observed)          { o.CI = issue.CIFailure }
func conflicting(o *observed)        { o.conflict = true }
func maintainers(o *observed)        { o.own = []string{"kindling/main.go"} }
func maintainerApproves(o *observed) { o.maintainerApproved = true }

func holdIssue(o *observed) { o.Issue.Labels = []github.Label{{Name: issue.LabelActionNeeded}} }

func rejectedReview(o *observed) {
	o.Review = &issue.Review{Head: o.PR.Head.SHA, Verdict: ledger.OutcomeChanges}
}
func unreviewed(o *observed) { o.Review = nil }

func rewriteLaneHead(o *observed) {
	o.PR.Head.SHA = "h2"
	o.Ledger = ledger.Ledger{Attempts: []ledger.Attempt{
		implemented("h", 1),
		doneRow(config.RoleResolver, withFrom("h"), withHead("h2")),
	}}
}

func prerequisiteOutcome(blocker int, row ledger.Attempt) func(*observed) {
	return func(o *observed) {
		o.blockedBy = []int{blocker}
		a := row
		a.Blockers = []int{blocker}
		o.Ledger.Attempts = []ledger.Attempt{a}
	}
}

var waitsOnPrerequisite = prerequisiteOutcome(5, kindlingRow(ledger.OutcomeLinked))

// decideInLane has every pull request reconcile once, as a resync does, then decides
// the one asked about.
func decideInLane(s *Kindling, limits config.Limits, subject int, all ...observed) action {
	var decided action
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
		s := &Kindling{}
		act := decideInLane(s, testLimits, subject, lanePR(5), lanePR(3))
		switch {
		case subject == 3 && act.kind != actRebase:
			t.Errorf("the better ranked PR: %v (%s), want rebase", act.kind, act.reason)
		case subject == 5 && (act.kind != actWait || !strings.Contains(act.reason, "PR #73")):
			t.Errorf("the other PR: %v (%s), want a wait naming PR #73", act.kind, act.reason)
		}
	}
}

// Reject keeping a blocked pull request at the head of the lane or counting it
// against the open pull request cap, which would stop its prerequisite starting.
func TestBlockedPullRequestLetsItsPrerequisiteRebase(t *testing.T) {
	s := &Kindling{}
	waiting, prerequisite := lanePR(3, waitsOnPrerequisite), lanePR(5)
	if act := decideInLane(s, testLimits, 5, waiting, prerequisite); act.kind != actRebase {
		t.Errorf("prerequisite PR: %v (%s), want rebase", act.kind, act.reason)
	}
	if act := decideInLane(s, testLimits, 3, waiting, prerequisite); act.kind != actWait || !strings.Contains(act.reason, "blocked by #5") {
		t.Errorf("blocked PR: %v (%s), want a wait naming issue #5", act.kind, act.reason)
	}
	s.noteLane(&prerequisite)
	if prerequisite.openPRs != 0 {
		t.Errorf("openPRs = %d, want 0: a PR waiting on a prerequisite does not use the cap", prerequisite.openPRs)
	}
}

// Reject excluding a pull request just because it linked a prerequisite that
// has since closed.
func TestPullRequestWithClosedPrerequisiteKeepsItsLanePlace(t *testing.T) {
	first := lanePR(3, waitsOnPrerequisite)
	first.blockedBy = nil
	if act := decideInLane(&Kindling{}, testLimits, 5, first, lanePR(5)); act.kind != actWait || !strings.Contains(act.reason, "PR #73") {
		t.Errorf("newer PR: %v (%s), want a wait behind PR #73", act.kind, act.reason)
	}
}

// Reject ordering the lane by issue rank, under which a low-priority pull
// request waits for as long as better-ranked ones keep arriving.
func TestTheOlderPullRequestGoesFirstWhateverItsRank(t *testing.T) {
	older := func(o *observed) { o.PR.Number = 60 }
	s := &Kindling{ranks: &ranking{keys: map[int]rankKey{3: {number: 3, priority: p1}, 5: {number: 5}}}}

	if act := decideInLane(s, testLimits, 5, lanePR(3), lanePR(5, older)); act.kind != actRebase {
		t.Errorf("the older PR of the lower-ranked issue: %v (%s), want rebase", act.kind, act.reason)
	}
	if act := decideInLane(s, testLimits, 3, lanePR(3), lanePR(5, older)); act.kind != actWait || !strings.Contains(act.reason, "PR #60") {
		t.Errorf("the newer PR of the better-ranked issue: %v (%s), want a wait behind PR #60", act.kind, act.reason)
	}
}

// Reject making a p0 wait its turn behind older pull requests.
func TestAP0PullRequestGoesAheadOfOlderOnes(t *testing.T) {
	s := &Kindling{ranks: &ranking{keys: map[int]rankKey{5: {number: 5, priority: p0}}}}

	if act := decideInLane(s, testLimits, 5, lanePR(3), lanePR(5)); act.kind != actRebase {
		t.Errorf("the p0's PR: %v (%s), want rebase", act.kind, act.reason)
	}
	if act := decideInLane(s, testLimits, 3, lanePR(3), lanePR(5)); act.kind != actWait || !strings.Contains(act.reason, "PR #75") {
		t.Errorf("the older PR: %v (%s), want a wait behind PR #75", act.kind, act.reason)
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
			f.edit(func(st *ghState) {
				st.Issue.FieldValues = fakePriorityValue("p1")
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
			if o.p0 != tc.wantP0 {
				t.Errorf("lane marks issue as p0 = %v, want %v", o.p0, tc.wantP0)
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
	s := &Kindling{sched: sched.New(sched.Options{Order: &ranking{}})}
	s.mu.Lock()
	s.awaitFirstSyncLocked([]github.Issue{{Number: 3}, {Number: 5}})
	s.mu.Unlock()

	o := lanePR(5)
	s.noteLane(&o)
	if act := derive(o, testLimits); act.kind != actWait {
		t.Errorf("before every issue is seen: %v (%s), want wait", act.kind, act.reason)
	}

	s.reconciled(3)
	s.reconciled(5)
	o = lanePR(5)
	s.noteLane(&o)
	if act := derive(o, testLimits); act.kind != actRebase {
		t.Errorf("once every issue is seen: %v (%s), want rebase", act.kind, act.reason)
	}
}

// Reject letting a pull request whose CI is pending after its rebase, or one
// a recheck still has to carry the review over to, leave the lane, which lets
// the next one start its own rebase.
func TestTheLaneHoldsAPullRequestAwaitingCI(t *testing.T) {
	for name, head := range map[string]observed{
		"CI pending":               lanePR(3, upToDate, ciRunning),
		"review not yet rechecked": lanePR(3, upToDate, ciRunning, rewriteLaneHead),
	} {
		t.Run(name, func(t *testing.T) {
			act := decideInLane(&Kindling{}, testLimits, 5, lanePR(5), head)
			if act.kind != actWait || !strings.Contains(act.reason, "PR #73") {
				t.Errorf("%v (%s), want a wait behind PR #73", act.kind, act.reason)
			}
		})
	}
}

// Reject ranking a pull request that still has to rebase ahead of one that is up
// to date and in CI: it would rebase while the other awaits its CI, and the two
// race. The rule is the order, not a stored head, so it holds when either
// reconciles first.
func TestAnUpToDatePullRequestKeepsItsPlaceAheadOfABetterRankedOne(t *testing.T) {
	a := lanePR(5, upToDate, ciRunning) // rebased, awaiting CI
	b := lanePR(3)                      // ranks first, approved and green, but behind
	if act := decideInLane(&Kindling{}, testLimits, 3, a, b); act.kind != actWait || !strings.Contains(act.reason, "PR #75") {
		t.Errorf("better ranked, behind: %v (%s), want a wait behind PR #75", act.kind, act.reason)
	}

	// Once A merges, B is the head and rebases.
	if act := decideInLane(&Kindling{}, testLimits, 3, b); act.kind != actRebase {
		t.Errorf("after A left the lane: %v (%s), want rebase", act.kind, act.reason)
	}
}

// Reject letting a pull request that kindling would not merge, or that cannot
// merge, block the others, however well it ranks.
func TestAPullRequestOutsideTheLaneNeverBlocks(t *testing.T) {
	for name, edit := range map[string]func(*observed){
		"left to the maintainer": maintainers,
		"held by issue label":    holdIssue,
		"held by pull request label": func(o *observed) {
			o.PR.Labels = []github.Label{{Name: issue.LabelActionNeeded}}
		},
		"waiting on a prerequisite": prerequisiteOutcome(5, kindlingRow(ledger.OutcomeLinked)),
		"conflicting":               conflicting,
		"CI failed":                 ciFailing,
		"changes requested":         rejectedReview,
		"not reviewed":              unreviewed,
		// Recovery owes a full review even when an earlier approval exists.
		"recovery on reviewed head": func(o *observed) {
			o.Rereview = true
		},
		"recovery on rebased head": func(o *observed) {
			ciRunning(o)
			rewriteLaneHead(o)
			o.Rereview = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			first := lanePR(3, upToDate, edit)
			if act := decideInLane(&Kindling{}, testLimits, 5, first, lanePR(5)); act.kind != actRebase {
				t.Errorf("%v (%s), want rebase", act.kind, act.reason)
			}
		})
	}
}

// A pull request outside the lane rebases as before, whatever the lane holds.
func TestAMaintainerMergedPullRequestIsStillRebased(t *testing.T) {
	if act := decideInLane(&Kindling{}, testLimits, 5, lanePR(3), lanePR(5, maintainers)); act.kind != actRebase {
		t.Errorf("%v (%s), want the rebase it always had", act.kind, act.reason)
	}
	o := lanePR(5, maintainers)
	s := &Kindling{}
	s.noteLane(&o)
	if o.laneAhead != 0 {
		t.Errorf("laneAhead = %d for a pull request outside the lane", o.laneAhead)
	}
}

// Reject starting a first implementation at the cap, and capping anything but
// that: a p0, planning and work on an issue that has a pull request. Pull
// requests the maintainer merges, and held ones, do not count.
func TestOpenPullRequestCap(t *testing.T) {
	limits := testLimits
	limits.OpenPRs = 2
	withOpen := func(prs ...observed) *Kindling {
		s := &Kindling{}
		for _, o := range prs {
			s.noteLane(&o)
		}
		return s
	}
	decide := func(s *Kindling, o observed) action {
		s.noteLane(&o)
		return derive(o, limits)
	}
	fresh := observed{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce}}
	two := []observed{lanePR(11), lanePR(12)}

	t.Run("an issue without a pull request starts below the cap", func(t *testing.T) {
		if act := decide(withOpen(two[0]), fresh); act.kind != actImplement {
			t.Errorf("%v (%s), want implement", act.kind, act.reason)
		}
	})
	t.Run("and waits at it, saying why", func(t *testing.T) {
		act := decide(withOpen(two...), fresh)
		if act.kind != actWait || !strings.Contains(act.reason, "limits.open_prs is 2") || !strings.Contains(act.reason, "2 open") {
			t.Errorf("%v (%s), want a wait naming the cap and the count", act.kind, act.reason)
		}
	})
	t.Run("a pull request the maintainer merges does not count", func(t *testing.T) {
		if act := decide(withOpen(two[0], lanePR(12, maintainers), lanePR(13, maintainers)), fresh); act.kind != actImplement {
			t.Errorf("%v (%s), want implement", act.kind, act.reason)
		}
	})
	t.Run("a held pull request does not count", func(t *testing.T) {
		if act := decide(withOpen(two[0], lanePR(12, holdIssue)), fresh); act.kind != actImplement {
			t.Errorf("%v (%s), want implement", act.kind, act.reason)
		}
	})
	// Reject capping a prerequisite because its dependants are waiting on it,
	// or exempting a pull request based on blockers alone.
	for _, tc := range []struct {
		name string
		cap  int
		row  ledger.Attempt
		want actionKind
	}{
		{"one linked prerequisite wait", 1, kindlingRow(ledger.OutcomeLinked), actImplement},
		{"two linked prerequisite waits", 2, kindlingRow(ledger.OutcomeLinked), actImplement},
		{"a deferred prerequisite wait", 1, kindlingRow(ledger.OutcomeDeferred), actImplement},
		{"a blocker without a waiting outcome", 1, doneRow(ledger.RoleKindling), actWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := limits
			limits.OpenPRs = tc.cap
			var prs []observed
			for i := range tc.cap {
				prs = append(prs, lanePR(11+i, prerequisiteOutcome(fresh.Issue.Number, tc.row)))
			}
			s := withOpen(prs...)
			o := fresh
			s.noteLane(&o)
			act := derive(o, limits)
			if act.kind != tc.want || tc.want == actWait && !strings.Contains(act.reason, "limits.open_prs is 1") {
				t.Errorf("%v (%s), want %v", act.kind, act.reason, tc.want)
			}
		})
	}
	t.Run("an issue with a pull request is worked at the cap", func(t *testing.T) {
		failing := lanePR(7, ciFailing)
		failing.Plan = inForce
		if act := decide(withOpen(two...), failing); act.kind != actRebase {
			t.Errorf("%v (%s), want rebase: a failed head that is behind rebases first, and a rebase opens no pull request", act.kind, act.reason)
		}
	})
	t.Run("a p0 is exempt", func(t *testing.T) {
		urgent := observed{Snapshot: issue.Snapshot{Issue: prioritised(openIssue(), "p0"), Plan: inForce}}
		if act := decide(withOpen(two...), urgent); act.kind != actImplement {
			t.Errorf("%v (%s), want implement", act.kind, act.reason)
		}
	})
	t.Run("planning is not held", func(t *testing.T) {
		if act := decide(withOpen(two...), observed{Snapshot: issue.Snapshot{Issue: openIssue()}}); act.kind != actPlan {
			t.Errorf("%v (%s), want plan", act.kind, act.reason)
		}
	})
	t.Run("zero is no cap", func(t *testing.T) {
		s := withOpen(two...)
		o := fresh
		s.noteLane(&o)
		if act := derive(o, testLimits); act.kind != actImplement {
			t.Errorf("%v (%s), want implement", act.kind, act.reason)
		}
	})
}

// Reject counting lower priority work, missing inherited priority, or using
// slot ordering to compare issues of the same priority.
func TestPlannedAheadUsesEffectivePriority(t *testing.T) {
	limits := testLimits
	limits.OpenPRs, limits.PlannedAhead = 1, 2
	inherited := labelled(7, issue.LabelTask)
	issues := []github.Issue{
		inherited,
		labelled(11, issue.LabelTask, issue.LabelNoPlan),
		prioritised(labelled(12, issue.LabelTask, issue.LabelNoPlan), "p2"),
		prioritised(labelled(13), "p2"),
		prioritised(labelled(14), "p1"),
	}
	s := &Kindling{
		lane:                 map[int]laneEntry{10: {owned: true}},
		readyImplementations: map[int]bool{11: true, 12: true},
		ranks:                &ranking{keys: rankKeys(issues, nil, map[int]bool{11: true}, map[int][]int{13: {11}, 14: {7}})},
	}
	for _, tt := range []struct {
		name  string
		issue github.Issue
		want  actionKind
	}{
		{"p0", prioritised(labelled(8), "p0"), actPlan},
		{"p1", prioritised(labelled(8), "p1"), actPlan},
		{"p2", prioritised(labelled(8), "p2"), actWait},
		{"p3", prioritised(labelled(8), "p3"), actWait},
		{"inherited p1", inherited, actPlan},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := observed{Snapshot: issue.Snapshot{Issue: tt.issue}}
			o.Issue.State = "open"
			s.noteLane(&o)
			act := derive(o, limits)
			if act.kind != tt.want || tt.want == actWait && !strings.Contains(act.reason, "2 first implementations") {
				t.Errorf("next = %s (%s), want %s", act.kind, act.reason, tt.want)
			}
		})
	}
}

// Reject holding replans, saved sessions or triage, and applying the limit
// when either setting is disabled.
func TestPlannedAheadExemptions(t *testing.T) {
	limits := testLimits
	limits.OpenPRs, limits.PlannedAhead = 1, 1
	for _, tt := range []struct {
		name string
		edit func(*observed, *config.Limits)
		want actionKind
	}{
		{"ordinary first plan", func(*observed, *config.Limits) {}, actWait},
		{"replan with PR", func(o *observed, _ *config.Limits) {
			o.PR = openPR("head", true)
			o.Replan = &ledger.Attempt{Triage: &ledger.Triage{Action: ledger.TriageRedo}}
		}, actPlan},
		{"replan without PR", func(o *observed, _ *config.Limits) {
			o.Replan = &ledger.Attempt{Triage: &ledger.Triage{Action: ledger.TriageRedo}}
		}, actPlan},
		{"saved plan", func(o *observed, _ *config.Limits) {
			o.Suspended = &issue.SuspendedJob{Kind: actPlan.String()}
		}, actPlan},
		{"plan before triage", func(o *observed, _ *config.Limits) {
			o.Ledger.Attempts = []ledger.Attempt{handoverStop("design")}
		}, actPlanStop},
		{"triage after planner budget", func(o *observed, limits *config.Limits) {
			limits.Attempts = 1
			o.Ledger.Attempts = []ledger.Attempt{failedRow(config.RolePlanner, "")}
		}, actTriage},
		{"zero planning limit", func(_ *observed, limits *config.Limits) { limits.PlannedAhead = 0 }, actPlan},
		{"zero pull request cap", func(_ *observed, limits *config.Limits) { limits.OpenPRs = 0 }, actPlan},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := observed{Snapshot: issue.Snapshot{Issue: openIssue()}, openPRs: 1, readyImplementations: 1, laneUnsettled: true}
			limits := limits
			tt.edit(&o, &limits)
			if act := derive(o, limits); act.kind != tt.want {
				t.Errorf("next = %s (%s), want %s", act.kind, act.reason, tt.want)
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
	f.edit(func(st *ghState) { st.TrackPR, st.CIStatus = true, "in_progress" })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(func() {
		cancel()
		f.s.jobs.Wait()
	})
	return f, ctx
}

func (f *fixture) listCapPR(n int) {
	f.t.Helper()
	f.add(labelled(n, issue.LabelTask))
	head := f.repo.Commit(issue.BranchName(n), map[string]string{"change.txt": "change\n"}, "change")
	pr := openPR(head, true)
	pr.Number, pr.Base.Ref, pr.Head.Ref = 70+n, "main", issue.BranchName(n)
	f.edit(func(st *ghState) { st.OtherPRs = append(st.OtherPRs, *pr) })
}

func (f *fixture) requireCapWait(n, count int) {
	f.t.Helper()
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	st := f.s.status[n]
	if f.s.running[n] != nil || !f.s.capped[n] || f.s.waitsForSlot(n) || st.Action != actWait.String() ||
		!strings.Contains(st.Reason, fmt.Sprintf("%d open", count)) || !strings.Contains(st.Reason, "limits.open_prs is") {
		f.t.Fatalf("issue #%d: running %t, capped %t, waiting for slot %t, status %+v. Want a cap wait with count %d",
			n, f.s.running[n] != nil, f.s.capped[n], f.s.waitsForSlot(n), st, count)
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
	if st.Action != actWait.String() || !strings.Contains(st.Reason, "limits.planned_ahead is 1") ||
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

	f.edit(func(st *ghState) { st.OtherPRs[0].State = "closed" })
	f.s.requeueAfterMerge(11)
	for f.s.queueLen() > 0 {
		f.stepCapQueue(ctx)
	}
	for _, n := range []int{7, 8} {
		if f.s.capped[n] || !f.s.waitsForSlot(n) {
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

	f.edit(func(st *ghState) { st.CIStatus = "completed" })
	f.must()
	if !merged(f.state()) {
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
	f.s.jobs.Wait()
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
				f.edit(func(st *ghState) {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
				})
				f.must()
			case "closure":
				f.edit(func(st *ghState) { st.setIssueState(7, "closed", "not_planned") })
				f.must()
			case "blocker":
				f.edit(func(st *ghState) { st.Edges = map[int][]int{7: {10}} })
				f.s.resync(ctx)
			}
			if !f.s.queued(8) {
				t.Fatal("the held plan was not queued")
			}
			for f.s.queueLen() > 0 {
				f.stepCapQueue(ctx)
			}
			if st := f.s.status[8]; st.Action != actPlan.String() || !f.s.waitsForSlot(8) {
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
	f.edit(func(st *ghState) { st.Issue.Labels = labelsNamed(issue.LabelTask) })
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
	f.s.jobs.Wait()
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
	var observations []observed
	var actions []action
	for _, n := range []int{7, 8} {
		o, err := f.s.observe(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		f.s.noteLane(&o)
		act := derive(o, f.s.config().Limits)
		if act.kind != actImplement {
			t.Fatalf("issue #%d: %s (%s), want implement", n, act.kind, act.reason)
		}
		observations, actions = append(observations, o), append(actions, act)
	}
	for i, o := range observations {
		act := actions[i]
		if err := f.s.start(ctx, o, act, act.kind.String(), func(ctx context.Context, j *attempt.Job) error {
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
	f.s.jobs.Wait()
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
	f.edit(func(st *ghState) { st.FailOn = "POST pulls" })
	f.s.resync(ctx)
	if n, ok := f.s.sched.Next(ctx); !ok || n != 7 {
		t.Fatalf("first issue = #%d, want #7", n)
	}
	if err := f.s.reconcileListed(ctx, 7); err != nil {
		t.Fatal(err)
	}
	f.s.sched.Done(7)
	f.s.jobs.Wait()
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
	fakeGitHub
	created chan struct{}
	release chan struct{}
}

func (g capPRGate) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := g.fakeGitHub.RoundTrip(r)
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
	tracker := capPRGate{fakeGitHub{file: f.file, origin: f.repo.Origin}, make(chan struct{}), make(chan struct{})}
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
	f.edit(func(st *ghState) {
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
	f.edit(func(st *ghState) { st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelTask}) })
	f.seedReplan(ledger.OutcomeDesign, attemptRow(""))
	f.replanStep(actTriage)
	f.replanStep(actUnblock)
	if f.state().PR.State != "closed" || branchPushed(f) {
		t.Fatal("triage did not close the PR and delete its branch")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(func() {
		cancel()
		f.s.jobs.Wait()
	})
	if next := f.next(); next.kind != actPlan {
		t.Fatalf("next = %s (%s), want replacement plan", next.kind, next.reason)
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
	if fresh == nil || fresh.Kind != actImplement.String() {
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
	f.s.jobs.Wait()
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
	f.edit(func(st *ghState) { st.Issue.FieldValues = fakePriorityValue("p0") })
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
			f.seed(func(d *issue.Document) { d.Suspended = &issue.SuspendedJob{Kind: actImplement.String()} })
			f.add(labelled(8, issue.LabelTask, issue.LabelNoPlan))
			if name == "held" {
				f.edit(func(st *ghState) {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
				})
			} else {
				f.add(labelled(11))
				f.edit(func(st *ghState) { st.Edges = map[int][]int{7: {11}} })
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
		pr := openPR(head, true)
		pr.Number, pr.Base.Ref, pr.Head.Ref = 82, "main", issue.BranchName(12)
		f.edit(func(st *ghState) {
			st.OtherPRs = []github.PR{*pr}
			st.CIStatus = "in_progress"
		})
		return f
	}
	holdPR := func(st *ghState) {
		st.OtherPRs[0].Labels = []github.Label{{Name: issue.LabelActionNeeded}}
	}
	skipPRIssue := func(f *fixture, skip bool) {
		f.edit(func(st *ghState) {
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
		if f.s.capped[7] != capped || f.s.waitsForSlot(7) == capped {
			t.Fatalf("issue #7 capped = %t, waiting for a slot = %t, want %t and %t",
				f.s.capped[7], f.s.waitsForSlot(7), capped, !capped)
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
		f.edit(func(st *ghState) { st.Unlisted = map[int]bool{12: true} })
		f.s.resync(t.Context())
		if f.s.selected[12] {
			t.Fatal("the unlisted issue was selected on the first resync")
		}
		f.s.reconciled(7)
		if !f.s.snapshot().Synced {
			t.Fatal("first sync is still pending")
		}
		f.edit(func(st *ghState) { delete(st.Unlisted, 12) })
		f.s.resync(t.Context())
		f.must()
		checkTask(t, f, true)
	})
	t.Run("pull request read fails", func(t *testing.T) {
		f := setup(t, ordinaryPath)
		f.s.resync(t.Context())
		f.edit(func(st *ghState) { st.FailOn = "GET pulls/82" })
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
		if entry, ok := f.s.lane[12]; !ok || entry.owned {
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
		newer := lanePR(7, func(o *observed) { o.PR.Number = 83 })
		f.s.noteLane(&older)
		f.s.noteLane(&newer)
		if newer.laneAhead != 82 || newer.openPRs != 1 {
			t.Fatalf("PR #83 has PR #%d ahead and %d other open PRs, want #82 and 1", newer.laneAhead, newer.openPRs)
		}

		skipPRIssue(f, true)
		f.s.resync(t.Context())
		f.s.noteLane(&newer)
		if newer.laneAhead != 0 || newer.openPRs != 0 {
			t.Fatalf("after deselection, PR #83 has laneAhead = %d and openPRs = %d, want both 0", newer.laneAhead, newer.openPRs)
		}
		t.Run("pass in flight cannot restore the entry", func(t *testing.T) {
			f.s.noteLane(&older)
			f.s.noteLane(&newer)
			if newer.laneAhead != 0 || newer.openPRs != 0 {
				t.Fatalf("after the late pass, PR #83 has laneAhead = %d and openPRs = %d, want both 0", newer.laneAhead, newer.openPRs)
			}
		})
	})
}

// Reject leaving work held by the cap until the next resync when a counted
// pull request starts waiting on its prerequisite or closes.
func TestFreeingOpenPullRequestCapacityRequeuesCappedIssues(t *testing.T) {
	for name, edit := range map[string]func(*observed){
		"waits on a prerequisite": prerequisiteOutcome(7, kindlingRow(ledger.OutcomeLinked)),
		"closes":                  func(o *observed) { o.PR.State = "closed" },
	} {
		t.Run(name, func(t *testing.T) {
			s := &Kindling{sched: sched.New(sched.Options{Order: &ranking{}}), capped: map[int]bool{7: true, 8: false}}
			o := lanePR(11)
			s.noteLane(&o)
			edit(&o)
			s.noteLane(&o)
			s.noteLane(&o)
			if got := s.queueLen(); got != 1 {
				t.Fatalf("queued %d issues, want 1", got)
			}
			if n, _ := s.sched.Next(context.Background()); n != 7 {
				t.Errorf("queued issue #%d, want #7", n)
			}
		})
	}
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
	f.s.lane = map[int]laneEntry{8: {pr: 78, owned: true}, 9: {pr: 79}}
	f.s.listedPRs = map[int]*github.PR{7: f.state().PR}
	f.s.capped = map[int]bool{10: true, 11: false}

	f.must()

	if !merged(f.state()) {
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
	if _, ok := f.s.lane[7]; ok {
		t.Error("the merged pull request is still in the lane")
	}
	if _, ok := f.s.listedPRs[7]; ok {
		t.Error("the merged pull request is still in the listing")
	}
}

// Reject asking a model to judge an empty interdiff, and skipping it for a
// change: the first costs a model run to confirm nothing, the second carries a
// review over a change nobody read.
func TestRecheckSkipsTheModelOnlyForAnEmptyInterdiff(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		h := &scriptedReviewer{}
		f, head := reviewFixture(t, h, false, "")
		f.s.config().Models, f.s.config().Roles = independenceConfig()
		f.record(doneRow(config.RoleImplementer, withProfile("one/a/low"), withHead(head)))
		o, err := f.s.observe(context.Background(), 7)
		if err != nil {
			t.Fatal(err)
		}
		o.Review = &issue.Review{Head: head, Verdict: ledger.OutcomeApprove, Profile: "two/c/low", Summary: "fine", Family: "same", Author: "one/a/low"}

		if err := runRecheck(f.s, context.Background(), jobOf(o), o, "two/d/low"); err != nil {
			t.Fatal(err)
		}

		if len(h.specs) != 0 {
			t.Errorf("the harness ran %d times", len(h.specs))
		}
		last := f.lastAttempt(config.RoleRechecker)
		if last.Outcome != ledger.OutcomeHolds || !strings.Contains(last.Detail, "No model was asked") || last.Cost != 0 {
			t.Errorf("attempt = %+v, want holds without a model", last)
		}
		if reviews := f.postedReviews(); len(reviews) != 1 || reviews[0].Head != head || reviews[0].Carried == nil || !strings.Contains(reviews[0].Carried.Note, "interdiff was empty") {
			t.Errorf("reviews = %+v, want the review carried over to the head", reviews)
		}
		// An unused other-family rechecker must not erase the original disclosure.
		comments := f.state().Comments[70]
		if len(comments) != 1 || !strings.Contains(comments[0].Body, "**Same model family.** This judgment comes from the model family of `one/a/low`") {
			t.Errorf("PR comments = %+v, want the original same-family disclosure", comments)
		}
	})
	t.Run("not empty", func(t *testing.T) {
		h := &scriptedReviewer{results: []string{`{"verdict":"stale","summary":"the change moved"}`}}
		f, _ := reviewFixture(t, h, true, "two/c/low")
		o, err := f.s.observe(context.Background(), 7)
		if err != nil {
			t.Fatal(err)
		}

		if err := runRecheck(f.s, context.Background(), jobOf(o), o, "two/c/low"); err != nil {
			t.Fatal(err)
		}

		if len(h.specs) != 1 {
			t.Errorf("the harness ran %d times, want once", len(h.specs))
		}
		if last := f.lastAttempt(config.RoleRechecker); last.Outcome != ledger.OutcomeStale {
			t.Errorf("attempt = %+v, want the model's verdict", last)
		}
	})
}

// A real holds verdict must replace the earlier review's family relation with
// the rechecker's relation to the writer of the current head.
func TestRecheckThatHoldsUpdatesModelFamilyDisclosure(t *testing.T) {
	h := &scriptedReviewer{results: []string{`{"verdict":"holds","summary":"the change still holds"}`}}
	f, head := reviewFixture(t, h, true, "one/b/low")
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleRechecker] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.record(doneRow(config.RoleFixer, withProfile("one/a/low"), withHead(head)))
	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}

	if err := runRecheck(f.s, ctx, jobOf(o), o, "two/c/low"); err != nil {
		t.Fatal(err)
	}

	comments := f.state().Comments[70]
	if len(comments) != 2 {
		t.Fatalf("posted %d comments, want the earlier review and the carried review", len(comments))
	}
	body := comments[1].Body
	if !strings.Contains(body, "the change still holds") ||
		!strings.Contains(body, "**Same model family.** This judgment comes from the model family of `one/a/low`") {
		t.Errorf("carried review does not show the rechecker's judgment and disclosure:\n%s", body)
	}
}

// A change to kindling that a trusted login approved is one kindling merges, so
// it takes its place in the lane and counts against the cap. Treating every
// such pull request as the maintainer's would let it rebase beside the lane's
// head and let a new implementation start at the cap.
func TestAnApprovedChangeToKindlingJoinsTheLaneAndTheCap(t *testing.T) {
	approved := lanePR(3, maintainers, maintainerApproves)
	if act := decideInLane(&Kindling{}, testLimits, 5, approved, lanePR(5)); act.kind != actWait || !strings.Contains(act.reason, "PR #73") {
		t.Errorf("the other PR: %v (%s), want a wait behind PR #73", act.kind, act.reason)
	}
	// While approval is pending it stays outside, as before.
	pending := lanePR(3, maintainers)
	if act := decideInLane(&Kindling{}, testLimits, 5, pending, lanePR(5)); act.kind != actRebase {
		t.Errorf("behind a change awaiting approval: %v (%s), want rebase", act.kind, act.reason)
	}

	limits := testLimits
	limits.OpenPRs = 2
	s := &Kindling{}
	for _, o := range []observed{lanePR(11), lanePR(12, maintainers, maintainerApproves)} {
		s.noteLane(&o)
	}
	fresh := observed{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce}}
	s.noteLane(&fresh)
	if act := derive(fresh, limits); act.kind != actWait || !strings.Contains(act.reason, "2 open") {
		t.Errorf("at the cap with an approved self-change: %v (%s), want a wait", act.kind, act.reason)
	}
}
