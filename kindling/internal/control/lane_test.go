package control

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// lanePR is issue n's approved, green pull request, behind the default branch,
// whose number is 70+n. Lower issue numbers rank first.
func lanePR(n int, edit ...func(*observed)) observed {
	o := observed{
		issue: github.Issue{Number: n, State: "open"}, pr: &github.PR{Number: 70 + n, State: "open"},
		ci: ciSuccess, behind: true, review: &Review{Head: "h", Verdict: outcomeApprove},
	}
	o.pr.Head.SHA = "h"
	for _, e := range edit {
		e(&o)
	}
	return o
}

func upToDate(o *observed)           { o.behind = false }
func ciRunning(o *observed)          { o.ci = ciPending }
func ciFailing(o *observed)          { o.ci = ciFailure }
func conflicting(o *observed)        { o.conflict = true }
func maintainers(o *observed)        { o.own = []string{"kindling/main.go"} }
func maintainerApproves(o *observed) { o.maintainerApproved = true }
func holdIssue(o *observed)          { o.issue.Labels = []github.Label{{Name: labelActionNeeded}} }
func rejectedReview(o *observed) {
	o.review = &Review{Head: o.pr.Head.SHA, Verdict: outcomeChanges}
}
func unreviewed(o *observed) { o.review = nil }

func rewriteLaneHead(o *observed) {
	o.pr.Head.SHA = "h2"
	o.ledger = Ledger{Attempts: []Attempt{
		implemented("h", 1),
		doneRow(config.RoleResolver, withFrom("h"), withHead("h2")),
	}}
}

func prerequisiteOutcome(blocker int, row Attempt) func(*observed) {
	return func(o *observed) {
		o.blockedBy = []int{blocker}
		a := row
		a.Blockers = []int{blocker}
		o.ledger.Attempts = []Attempt{a}
	}
}

var waitsOnPrerequisite = prerequisiteOutcome(5, kindlingRow(outcomeLinked))

// decideInLane has every pull request reconcile once, as a resync does, then decides
// the one asked about.
func decideInLane(s *Kindling, limits config.Limits, subject int, all ...observed) action {
	var decided action
	for _, o := range all {
		s.noteLane(&o)
	}
	for _, o := range all {
		s.noteLane(&o)
		if o.issue.Number == subject {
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
	older := func(o *observed) { o.pr.Number = 60 }
	s := &Kindling{ranks: map[int]rankKey{3: {number: 3, priority: p1}, 5: {number: 5}}}

	if act := decideInLane(s, testLimits, 5, lanePR(3), lanePR(5, older)); act.kind != actRebase {
		t.Errorf("the older PR of the lower-ranked issue: %v (%s), want rebase", act.kind, act.reason)
	}
	if act := decideInLane(s, testLimits, 3, lanePR(3), lanePR(5, older)); act.kind != actWait || !strings.Contains(act.reason, "PR #60") {
		t.Errorf("the newer PR of the better-ranked issue: %v (%s), want a wait behind PR #60", act.kind, act.reason)
	}
}

// Reject making a p0 wait its turn behind older pull requests.
func TestAP0PullRequestGoesAheadOfOlderOnes(t *testing.T) {
	s := &Kindling{ranks: map[int]rankKey{5: {number: 5, priority: p0}}}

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
			log := slog.New(slog.NewTextHandler(&logs, nil))
			gh, err := github.New("o/r", testApp(t), fakeGitHub{file: f.file, origin: f.repo.origin}, log)
			if err != nil {
				t.Fatal(err)
			}
			f.s.gh = gh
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
	s := &Kindling{queue: newQueue(nil)}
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
			o.pr.Labels = []github.Label{{Name: labelActionNeeded}}
		},
		"waiting on a prerequisite": prerequisiteOutcome(5, kindlingRow(outcomeLinked)),
		"conflicting":               conflicting,
		"CI failed":                 ciFailing,
		"changes requested":         rejectedReview,
		"not reviewed":              unreviewed,
		// Recovery owes a full review even when an earlier approval exists.
		"recovery on reviewed head": func(o *observed) {
			o.rereview = true
		},
		"recovery on rebased head": func(o *observed) {
			ciRunning(o)
			rewriteLaneHead(o)
			o.rereview = true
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
	fresh := observed{issue: openIssue(), plan: inForce}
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
		row  Attempt
		want actionKind
	}{
		{"one linked prerequisite wait", 1, kindlingRow(outcomeLinked), actImplement},
		{"two linked prerequisite waits", 2, kindlingRow(outcomeLinked), actImplement},
		{"a deferred prerequisite wait", 1, kindlingRow(outcomeDeferred), actImplement},
		{"a blocker without a waiting outcome", 1, doneRow(roleKindling), actWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := limits
			limits.OpenPRs = tc.cap
			var prs []observed
			for i := range tc.cap {
				prs = append(prs, lanePR(11+i, prerequisiteOutcome(fresh.issue.Number, tc.row)))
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
		failing.plan = inForce
		if act := decide(withOpen(two...), failing); act.kind != actRebase {
			t.Errorf("%v (%s), want rebase: a failed head that is behind rebases first, and a rebase opens no pull request", act.kind, act.reason)
		}
	})
	t.Run("a p0 is exempt", func(t *testing.T) {
		urgent := observed{issue: prioritised(openIssue(), "p0"), plan: inForce}
		if act := decide(withOpen(two...), urgent); act.kind != actImplement {
			t.Errorf("%v (%s), want implement", act.kind, act.reason)
		}
	})
	t.Run("planning is not held", func(t *testing.T) {
		if act := decide(withOpen(two...), observed{issue: openIssue()}); act.kind != actPlan {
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

// Reject relying only on reconciled pull requests or on first-sync completion
// for the cap, leaving a disproved count in place, and replacing a known entry
// with less specific information from the list. Reject keeping a deselected
// pull request in the cap or merge order, even when a pass is still in flight,
// and failing to count the pull request again when its issue is reselected.
func TestResyncCountsOpenPullRequestsBeforeTheirPass(t *testing.T) {
	const ordinaryPath = "docs/change.md"
	setup := func(t *testing.T, path string) *fixture {
		t.Helper()
		f := priorityFixture(t, labelTask, labelNoPlan)
		f.s.config().Limits.OpenPRs = 1
		f.s.config().Slots = 0
		f.add(labelled(12, labelTask, labelNoPlan))
		head := f.repo.commit(branchName(12), map[string]string{path: "change\n"}, "change")
		pr := openPR(head, true)
		pr.Number, pr.Base.Ref, pr.Head.Ref = 82, "main", branchName(12)
		f.edit(func(st *ghState) {
			st.OtherPRs = []github.PR{*pr}
			st.CIStatus = "in_progress"
		})
		return f
	}
	holdPR := func(st *ghState) {
		st.OtherPRs[0].Labels = []github.Label{{Name: labelActionNeeded}}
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
		if f.s.capped[7] != capped || f.s.waiting[7] == capped {
			t.Fatalf("issue #7 capped = %t, waiting for a slot = %t, want %t and %t",
				f.s.capped[7], f.s.waiting[7], capped, !capped)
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
			if got, ok := f.s.queue.get(ctx); !ok || got != want {
				t.Fatalf("dequeued issue #%d, want #%d", got, want)
			}
		}
		if err := f.reconcileQueued(ctx, 7); err != nil {
			t.Fatal(err)
		}
		checkTask(t, f, true)
		if f.s.queue.len() != 0 {
			t.Fatal("the capped issue was already requeued")
		}
		f.edit(holdPR)
		if err := f.reconcileQueued(ctx, 12); err != nil {
			t.Fatal(err)
		}
		if got, ok := f.s.queue.get(ctx); !ok || got != 7 {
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
			got, ok := f.s.queue.get(ctx)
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
		newer := lanePR(7, func(o *observed) { o.pr.Number = 83 })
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
		"waits on a prerequisite": prerequisiteOutcome(7, kindlingRow(outcomeLinked)),
		"closes":                  func(o *observed) { o.pr.State = "closed" },
	} {
		t.Run(name, func(t *testing.T) {
			s := &Kindling{capped: map[int]bool{7: true, 8: false}}
			s.queue = newQueue(s.before)
			o := lanePR(11)
			s.noteLane(&o)
			edit(&o)
			s.noteLane(&o)
			s.noteLane(&o)
			if got := s.queue.len(); got != 1 {
				t.Fatalf("queued %d issues, want 1", got)
			}
			if n, _ := s.queue.get(context.Background()); n != 7 {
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
	for f.s.queue.len() > 0 {
		n, _ := f.s.queue.get(context.Background())
		f.s.queue.done(n)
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
		o.review = &Review{Head: head, Verdict: outcomeApprove, Profile: "two/c/low", Summary: "fine", Family: "same", Author: "one/a/low"}

		if err := f.s.recheckJob(context.Background(), o, "two/d/low"); err != nil {
			t.Fatal(err)
		}

		if len(h.specs) != 0 {
			t.Errorf("the harness ran %d times", len(h.specs))
		}
		last := f.lastAttempt(config.RoleRechecker)
		if last.Outcome != outcomeHolds || !strings.Contains(last.Detail, "No model was asked") || last.Cost != 0 {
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
		h := &scriptedReviewer{results: []string{mustJSON(recheckerResult{Verdict: outcomeStale, Summary: "the change moved"})}}
		f, _ := reviewFixture(t, h, true, "two/c/low")
		o, err := f.s.observe(context.Background(), 7)
		if err != nil {
			t.Fatal(err)
		}

		if err := f.s.recheckJob(context.Background(), o, "two/c/low"); err != nil {
			t.Fatal(err)
		}

		if len(h.specs) != 1 {
			t.Errorf("the harness ran %d times, want once", len(h.specs))
		}
		if last := f.lastAttempt(config.RoleRechecker); last.Outcome != outcomeStale {
			t.Errorf("attempt = %+v, want the model's verdict", last)
		}
	})
}

// A real holds verdict must replace the earlier review's family relation with
// the rechecker's relation to the writer of the current head.
func TestRecheckThatHoldsUpdatesModelFamilyDisclosure(t *testing.T) {
	h := &scriptedReviewer{results: []string{mustJSON(recheckerResult{Verdict: outcomeHolds, Summary: "the change still holds"})}}
	f, head := reviewFixture(t, h, true, "one/b/low")
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleRechecker] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.record(doneRow(config.RoleFixer, withProfile("one/a/low"), withHead(head)))
	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}

	if err := f.s.recheckJob(ctx, o, "two/c/low"); err != nil {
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
	fresh := observed{issue: openIssue(), plan: inForce}
	s.noteLane(&fresh)
	if act := derive(fresh, limits); act.kind != actWait || !strings.Contains(act.reason, "2 open") {
		t.Errorf("at the cap with an approved self-change: %v (%s), want a wait", act.kind, act.reason)
	}
}
