package decide

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// laneNote records o's pull request on the board, as a pass does, and returns o
// with the place the board gives it.
func laneNote(b *lane.Board, limits config.Limits, o Facts) Facts {
	entry, open := LaneEntry(o)
	o.Place, _ = b.Note(
		lane.View{Ranks: new(backlog.Ranking).Next(nil), Limits: limits},
		lane.Sighting{Issue: o.Issue.Number, Entry: entry, Open: open, AwaitingPR: o.PR == nil && o.Issue.State == "open", Explicit: backlog.ExplicitPriority(o.Issue)},
	)
	return o
}

// decideInLane notes every pull request twice, as a resync and the pass after it
// do, then decides the one asked about.
func decideInLane(limits config.Limits, subject int, all ...Facts) Action {
	var b lane.Board
	var decided Action
	for _, o := range all {
		laneNote(&b, limits, o)
	}
	for _, o := range all {
		if noted := laneNote(&b, limits, o); o.Issue.Number == subject {
			decided = derive(noted, limits)
		}
	}
	return decided
}

func laneUpToDate(o *Facts)    { o.Behind = false }
func laneCIRunning(o *Facts)   { o.CI = issue.CIPending }
func laneCIFailing(o *Facts)   { o.CI = issue.CIFailure }
func laneConflicting(o *Facts) { o.Conflict = true }
func laneMaintainers(o *Facts) { o.Own = []string{"kindling/main.go"} }
func laneHeld(o *Facts) {
	o.Issue.Labels = []github.Label{{Name: issue.LabelActionNeeded}}
}
func laneUnreviewed(o *Facts) { o.Review = nil }
func laneRejected(o *Facts) {
	o.Review = &issue.Review{Head: o.PR.Head.SHA, Verdict: ledger.OutcomeChanges}
}

func laneRewritten(o *Facts) {
	o.PR.Head.SHA = "h2"
	o.Ledger = ledger.Ledger{Attempts: []ledger.Attempt{
		decidetest.Implemented("h", 1),
		decidetest.DoneRow(config.RoleResolver, decidetest.WithFrom("h"), decidetest.WithHead("h2")),
	}}
}

func lanePrerequisite(blocker int, row ledger.Attempt) func(*Facts) {
	return func(o *Facts) {
		o.BlockedBy = []int{blocker}
		a := row
		a.Blockers = []int{blocker}
		o.Ledger.Attempts = []ledger.Attempt{a}
	}
}

var laneLinked = lanePrerequisite(5, decidetest.KindlingRow(ledger.OutcomeLinked))

// Reject rebasing every approved, green pull request behind the default branch
// at once, which sends each through CI and merges only one of them.
func TestOnlyTheHeadOfTheLaneRebases(t *testing.T) {
	for _, subject := range []int{3, 5} {
		act := decideInLane(decidetest.Limits, subject, lanePR(5), lanePR(3))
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
	waiting, prerequisite := lanePR(3, laneLinked), lanePR(5)
	if act := decideInLane(decidetest.Limits, 5, waiting, prerequisite); act.Kind != ActRebase {
		t.Errorf("prerequisite PR: %v (%s), want rebase", act.Kind, act.Reason)
	}
	if act := decideInLane(decidetest.Limits, 3, waiting, prerequisite); act.Kind != ActWait || !strings.Contains(act.Reason, "blocked by #5") {
		t.Errorf("blocked PR: %v (%s), want a wait naming issue #5", act.Kind, act.Reason)
	}
	var b lane.Board
	laneNote(&b, decidetest.Limits, waiting)
	if open := laneNote(&b, decidetest.Limits, prerequisite).Place.OpenPRs; open != 0 {
		t.Errorf("openPRs = %d, want 0: a PR waiting on a prerequisite does not use the cap", open)
	}
}

// Reject excluding a pull request just because it linked a prerequisite that
// has since closed.
func TestPullRequestWithClosedPrerequisiteKeepsItsLanePlace(t *testing.T) {
	first := lanePR(3, laneLinked)
	first.BlockedBy = nil
	if act := decideInLane(decidetest.Limits, 5, first, lanePR(5)); act.Kind != ActWait || !strings.Contains(act.Reason, "PR #73") {
		t.Errorf("newer PR: %v (%s), want a wait behind PR #73", act.Kind, act.Reason)
	}
}

// Reject letting a pull request whose CI is pending after its rebase, or one
// a recheck still has to carry the review over to, leave the lane, which lets
// the next one start its own rebase.
func TestTheLaneHoldsAPullRequestAwaitingCI(t *testing.T) {
	for name, head := range map[string]Facts{
		"CI pending":               lanePR(3, laneUpToDate, laneCIRunning),
		"review not yet rechecked": lanePR(3, laneUpToDate, laneCIRunning, laneRewritten),
	} {
		t.Run(name, func(t *testing.T) {
			act := decideInLane(decidetest.Limits, 5, lanePR(5), head)
			if act.Kind != ActWait || !strings.Contains(act.Reason, "PR #73") {
				t.Errorf("%v (%s), want a wait behind PR #73", act.Kind, act.Reason)
			}
		})
	}
}

// Reject letting a pull request that kindling would not merge, or that cannot
// merge, block the others, however well it ranks.
func TestAPullRequestOutsideTheLaneNeverBlocks(t *testing.T) {
	for name, edit := range map[string]func(*Facts){
		"left to the maintainer": laneMaintainers,
		"held by issue label":    laneHeld,
		"held by pull request label": func(o *Facts) {
			o.PR.Labels = []github.Label{{Name: issue.LabelActionNeeded}}
		},
		"waiting on a prerequisite": laneLinked,
		"conflicting":               laneConflicting,
		"CI failed":                 laneCIFailing,
		"changes requested":         laneRejected,
		"not reviewed":              laneUnreviewed,
		// Recovery owes a full review even when an earlier approval exists.
		"recovery on reviewed head": func(o *Facts) { o.Rereview = true },
		"recovery on rebased head": func(o *Facts) {
			laneCIRunning(o)
			laneRewritten(o)
			o.Rereview = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			first := lanePR(3, laneUpToDate, edit)
			if act := decideInLane(decidetest.Limits, 5, first, lanePR(5)); act.Kind != ActRebase {
				t.Errorf("%v (%s), want rebase", act.Kind, act.Reason)
			}
		})
	}
}

// A pull request outside the lane rebases as before, whatever the lane holds.
func TestAMaintainerMergedPullRequestIsStillRebased(t *testing.T) {
	if act := decideInLane(decidetest.Limits, 5, lanePR(3), lanePR(5, laneMaintainers)); act.Kind != ActRebase {
		t.Errorf("%v (%s), want the rebase it always had", act.Kind, act.Reason)
	}
	var b lane.Board
	if ahead := laneNote(&b, decidetest.Limits, lanePR(5, laneMaintainers)).Place.Ahead; ahead != 0 {
		t.Errorf("laneAhead = %d for a pull request outside the lane", ahead)
	}
}

// Reject starting a first implementation at the cap, and capping anything but
// that: a p0, planning and work on an issue that has a pull request. Pull
// requests the maintainer merges, and held ones, do not count.
func TestOpenPullRequestCap(t *testing.T) {
	limits := decidetest.Limits
	limits.OpenPRs = 2
	under := func(limits config.Limits, o Facts, prs ...Facts) Action {
		var b lane.Board
		for _, pr := range prs {
			laneNote(&b, limits, pr)
		}
		return derive(laneNote(&b, limits, o), limits)
	}
	fresh := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce}}
	two := []Facts{lanePR(11), lanePR(12)}

	t.Run("an issue without a pull request starts below the cap", func(t *testing.T) {
		if act := under(limits, fresh, two[0]); act.Kind != ActImplement {
			t.Errorf("%v (%s), want implement", act.Kind, act.Reason)
		}
	})
	t.Run("and waits at it, saying why", func(t *testing.T) {
		act := under(limits, fresh, two...)
		if act.Kind != ActWait || !strings.Contains(act.Reason, "limits.open_prs is 2") || !strings.Contains(act.Reason, "2 open") {
			t.Errorf("%v (%s), want a wait naming the cap and the count", act.Kind, act.Reason)
		}
	})
	t.Run("a pull request the maintainer merges does not count", func(t *testing.T) {
		if act := under(limits, fresh, two[0], lanePR(12, laneMaintainers), lanePR(13, laneMaintainers)); act.Kind != ActImplement {
			t.Errorf("%v (%s), want implement", act.Kind, act.Reason)
		}
	})
	t.Run("a held pull request does not count", func(t *testing.T) {
		if act := under(limits, fresh, two[0], lanePR(12, laneHeld)); act.Kind != ActImplement {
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
		{"one linked prerequisite wait", 1, decidetest.KindlingRow(ledger.OutcomeLinked), ActImplement},
		{"two linked prerequisite waits", 2, decidetest.KindlingRow(ledger.OutcomeLinked), ActImplement},
		{"a deferred prerequisite wait", 1, decidetest.KindlingRow(ledger.OutcomeDeferred), ActImplement},
		{"a blocker without a waiting outcome", 1, decidetest.DoneRow(ledger.RoleKindling), ActWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := limits
			limits.OpenPRs = tc.cap
			var prs []Facts
			for i := range tc.cap {
				prs = append(prs, lanePR(11+i, lanePrerequisite(fresh.Issue.Number, tc.row)))
			}
			act := under(limits, fresh, prs...)
			if act.Kind != tc.want || tc.want == ActWait && !strings.Contains(act.Reason, "limits.open_prs is 1") {
				t.Errorf("%v (%s), want %v", act.Kind, act.Reason, tc.want)
			}
		})
	}
	t.Run("an issue with a pull request is worked at the cap", func(t *testing.T) {
		failing := lanePR(7, laneCIFailing)
		failing.Plan = decidetest.InForce
		if act := under(limits, failing, two...); act.Kind != ActRebase {
			t.Errorf("%v (%s), want rebase: a failed head that is behind rebases first, and a rebase opens no pull request", act.Kind, act.Reason)
		}
	})
	t.Run("a p0 is exempt", func(t *testing.T) {
		urgent := Facts{Snapshot: issue.Snapshot{Issue: githubtest.Prioritised(decidetest.OpenIssue(), "p0"), Plan: decidetest.InForce}}
		if act := under(limits, urgent, two...); act.Kind != ActImplement {
			t.Errorf("%v (%s), want implement", act.Kind, act.Reason)
		}
	})
	t.Run("planning is not held", func(t *testing.T) {
		if act := under(limits, Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}}, two...); act.Kind != ActPlan {
			t.Errorf("%v (%s), want plan", act.Kind, act.Reason)
		}
	})
	t.Run("zero is no cap", func(t *testing.T) {
		if act := under(decidetest.Limits, fresh, two...); act.Kind != ActImplement {
			t.Errorf("%v (%s), want implement", act.Kind, act.Reason)
		}
	})
}

// A change to kindling that a trusted login approved is one kindling merges, so
// it takes its place in the lane and counts against the cap. Treating every
// such pull request as the maintainer's would let it rebase beside the lane's
// head and let a new implementation start at the cap.
func TestAnApprovedChangeToKindlingJoinsTheLaneAndTheCap(t *testing.T) {
	approves := func(o *Facts) { o.MaintainerApproved = true }
	approved := lanePR(3, laneMaintainers, approves)
	if act := decideInLane(decidetest.Limits, 5, approved, lanePR(5)); act.Kind != ActWait || !strings.Contains(act.Reason, "PR #73") {
		t.Errorf("the other PR: %v (%s), want a wait behind PR #73", act.Kind, act.Reason)
	}
	// While approval is pending it stays outside, as before.
	pending := lanePR(3, laneMaintainers)
	if act := decideInLane(decidetest.Limits, 5, pending, lanePR(5)); act.Kind != ActRebase {
		t.Errorf("behind a change awaiting approval: %v (%s), want rebase", act.Kind, act.Reason)
	}

	limits := decidetest.Limits
	limits.OpenPRs = 2
	var b lane.Board
	for _, o := range []Facts{lanePR(11), lanePR(12, laneMaintainers, approves)} {
		laneNote(&b, limits, o)
	}
	fresh := laneNote(&b, limits, Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce}})
	if act := derive(fresh, limits); act.Kind != ActWait || !strings.Contains(act.Reason, "2 open") {
		t.Errorf("at the cap with an approved self-change: %v (%s), want a wait", act.Kind, act.Reason)
	}
}

// A ready pull request at the ceiling merges; a ceiling diagnosis would hold
// finished work.
func TestCeilingReadyPRMerges(t *testing.T) {
	o := lanePR(7, laneUpToDate)
	o.Spend.Outcome = issues.AtCeiling
	if next := derive(o, decidetest.SpendLimits()); next.Kind != ActMerge {
		t.Fatalf("next = %s (%s), want merge", next.Kind, next.Reason)
	}
}

// Failed head CI must neither hide a live queue entry nor keep the issue
// waiting after GitHub removes the entry.
func TestCeilingQueuedPRWithFailedCI(t *testing.T) {
	for _, tt := range []struct {
		name   string
		behind bool
	}{
		{name: "up to date"},
		{name: "behind", behind: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := lanePR(7, laneCIFailing)
			o.Behind = tt.behind
			o.CIFailed = []github.Job{{Name: "Checks", Conclusion: "failure"}}
			o.MergeQueue = github.MergeQueueState{Queued: true}
			o.Spend.Outcome = issues.AtCeiling
			c := ruled(decidetest.SpendLimits())
			c.Rules.QueueConfigured = true

			if got := c.Derive(o); got.Kind != ActWait || got.Reason != "PR #77 is in the merge queue" {
				t.Errorf("queued: %s (%s), want a wait in the merge queue", got.Kind, got.Reason)
			}
			o.MergeQueue.Queued = false
			if got := c.Derive(o); got.Kind != ActDiagnose {
				t.Errorf("after queue removal: %s (%s), want diagnosis", got.Kind, got.Reason)
			}
		})
	}
}

// Reject a hold for a diagnosed fix that does not say what installing it takes.
func TestCeilingRecoveryProblemHold(t *testing.T) {
	o := Facts{Snapshot: issue.Snapshot{
		Issue: decidetest.OpenIssue(),
		Ledger: ledger.Ledger{Attempts: []ledger.Attempt{{
			Role:             ledger.RoleKindling,
			Outcome:          ledger.OutcomeDeferred,
			Blockers:         []int{41},
			CeilingDiagnosis: &ledger.CeilingDiagnosis{Role: config.RolePlanner},
		}}},
	}}
	for _, tc := range []struct {
		problem error
		do      string
	}{
		{ErrRecoveryInstallation, "Install a build with an identifiable commit containing the linked fix, then release the issue."},
		{ErrRecoveryOffDefault, "Bring the linked fix's merge commit into the default branch"},
		{ErrRecoveryUpdateFailed, "Correct the cause of the update error"},
	} {
		o.RecoveryProblem = tc.problem
		got := derive(o, decidetest.SpendLimits())
		if got.Kind != ActEscalate || got.Statement == nil || got.Statement.Category != ledger.CategoryInstallation ||
			!strings.Contains(got.Statement.Do, tc.do) || !strings.Contains(got.Reason, tc.problem.Error()) {
			t.Errorf("%v: action = %s (%s), statement %+v", tc.problem, got.Kind, got.Reason, got.Statement)
		}
	}
}
