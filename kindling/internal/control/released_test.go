package control

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

var blockedNeed = &Need{
	Kind: needPrerequisite, Summary: "Blocked by #30, #31: both change the queue",
	What: "The queue needs the typed Need.", Why: "The planner cannot change two issues' code.",
}

// stoppedBy is the ledger of a hold that the maintainer released.
func stoppedBy(role string, need *Need) []Attempt {
	return []Attempt{
		{Role: role, Outcome: outcomeStopped, Need: need},
		{Role: config.RoleTriager, Outcome: outcomeDone, Triage: &Triage{Action: triageMaintainer}},
		{Role: roleKindling, Outcome: outcomeEscalated},
		{Role: roleKindling, Outcome: outcomeReleased},
	}
}

func TestNeedNamedIssues(t *testing.T) {
	for _, tc := range []struct {
		name string
		need Need
		want []int
	}{
		{"summary list", Need{Summary: "Blocked by #30, #31: x"}, []int{30, 31}},
		{"issue and summary without duplicates, zero or itself", Need{Issue: 31, Summary: "Blocked by #7, #30, #31: x"}, []int{31, 30}},
		// A number that the summary mentions elsewhere is not a named blocker.
		{"other summary", Need{Summary: "Needs #30 first"}, nil},
		{"list after the prefix", Need{Summary: "Blocked by #30: see #31"}, []int{30}},
	} {
		if got := tc.need.namedIssues(7); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestReleasedPrerequisite(t *testing.T) {
	other := &Need{Kind: needDesign, Summary: "Blocked by #30: x"}
	mechanical := stoppedBy(config.RoleResolver, blockedNeed)
	mechanical[0].Outcome = outcomeNotMechanical
	for _, tc := range []struct {
		name     string
		attempts []Attempt
		want     bool
	}{
		{"planner prerequisite", stoppedBy(config.RolePlanner, blockedNeed), true},
		{"resolver prerequisite", mechanical, true},
		{"another kind of need", stoppedBy(config.RolePlanner, other), false},
		{"not the last entry", append(stoppedBy(config.RolePlanner, blockedNeed), Attempt{Role: config.RoleImplementer, Outcome: outcomeFailed}), false},
		{"an attempt between the stop and the hold", append([]Attempt{{Role: config.RoleImplementer, Outcome: outcomeStopped, Need: blockedNeed}, {Role: config.RoleImplementer, Outcome: outcomeFailed}}, stoppedBy(config.RolePlanner, other)[1:]...), false},
	} {
		if got := (Ledger{Attempts: tc.attempts}).releasedPrerequisite() != nil; got != tc.want {
			t.Errorf("%s: found = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDeriveReleasedPrerequisite(t *testing.T) {
	limits := withTriage
	released := func(role string, need *Need) Ledger { return Ledger{Attempts: stoppedBy(role, need)} }
	replan := &Attempt{Triage: &Triage{Action: triageChange}}
	other := &Need{Kind: needDesign, Summary: "Blocked by #30: x"}

	for _, tc := range []struct {
		name string
		o    observed
		want actionKind
	}{
		{"link before planning", observed{issue: openIssue(), namedOpen: []int{30}, ledger: released(config.RolePlanner, blockedNeed)}, actUnblock},
		{"inside a replan", observed{issue: openIssue(), replan: replan, namedOpen: []int{30}, ledger: released(config.RolePlanner, blockedNeed)}, actUnblock},
		{"a blocker GitHub records", observed{issue: openIssue(), blockedBy: []int{30}, namedOpen: []int{30}, ledger: released(config.RolePlanner, blockedNeed)}, actWait},
		{"one link already recorded", observed{issue: openIssue(), blockedBy: []int{30}, namedOpen: []int{30, 31}, ledger: released(config.RolePlanner, blockedNeed)}, actUnblock},
		{"every named issue closed", observed{issue: openIssue(), ledger: released(config.RolePlanner, blockedNeed)}, actPlan},
		{"another kind of stop", observed{issue: openIssue(), ledger: released(config.RolePlanner, other)}, actPlan},
	} {
		got := derive(tc.o, limits)
		if got.kind != tc.want {
			t.Errorf("%s: %v (%s), want %v", tc.name, got.kind, got.reason, tc.want)
		}
	}
}

// Reject treating the release as the end of the link, or waiting after
// the prerequisite has closed.
func TestDeriveReleasedLinkedPrerequisite(t *testing.T) {
	need := prerequisiteNeed(30)
	linked := []Attempt{
		{Role: config.RoleImplementer, Outcome: outcomeStopped, Need: &need},
		{Role: roleKindling, Outcome: outcomeLinked, Blockers: []int{30}},
	}
	hold := []Attempt{
		{Role: roleKindling, Outcome: outcomeEscalated},
		{Role: roleKindling, Outcome: outcomeReleased},
	}
	operatorStop := Attempt{Role: config.RoleImplementer, Outcome: outcomeStopped}
	pr := openPR("h1", false)
	for _, tc := range []struct {
		name     string
		pr       *github.PR
		after    []Attempt
		blockers []int
		want     actionKind
	}{
		{"open blocker after release", pr, hold, []int{30}, actWait},
		{"open blocker after two releases and an operator stop", pr, slices.Concat(hold, []Attempt{operatorStop}, hold), []int{30}, actWait},
		{"closed blocker after release", pr, hold, nil, actMerge},
		{"closed blocker without a hold", pr, nil, nil, actMerge},
		{"open blocker without a pull request", nil, hold, []int{30}, actWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := observed{
				issue:     openIssue(),
				pr:        tc.pr,
				ci:        ciSuccess,
				review:    &Review{Head: "h1", Verdict: outcomeApprove},
				ledger:    Ledger{Attempts: slices.Concat(linked, tc.after)},
				blockedBy: tc.blockers,
			}
			got := derive(o, withTriage)
			if got.kind != tc.want {
				t.Fatalf("next = %v (%s), want %v", got.kind, got.reason, tc.want)
			}
			if tc.want == actWait && !strings.Contains(got.reason, "blocked by #30") {
				t.Errorf("wait reason = %q, want blocker #30", got.reason)
			}
		})
	}
}

// Reject a release that lets reconciliation work on or merge a linked PR
// while the prerequisite is open.
func TestReleasedLinkedPullRequestWaits(t *testing.T) {
	f, h := replanFixture(t, nil)
	need := prerequisiteNeed(30)
	head := f.seedReplan(outcomeApprove, Attempt{
		Role: config.RoleImplementer, Outcome: outcomeStopped, Need: &need,
	})
	f.add(github.Issue{Number: 30})
	f.replanStep(actUnblock)
	f.edit(func(st *ghState) {
		st.PR.Labels = append(st.PR.Labels, github.Label{Name: labelActionNeeded})
	})
	f.replanStep(actRecordHold)
	f.edit(func(st *ghState) {
		st.PR.Labels = slices.DeleteFunc(st.PR.Labels, func(l github.Label) bool {
			return l.Name == labelActionNeeded
		})
	})
	f.replanStep(actRelease)
	f.must()
	f.s.jobs.Wait()
	if didMerge := merged(f.state()); didMerge || len(h.specs) != 0 {
		t.Fatalf("while #30 was open, merged = %t and agent runs = %d", didMerge, len(h.specs))
	}
	requireNext(t, f, actWait)

	f.edit(func(st *ghState) { st.update(30, func(i *github.Issue) { i.State = "closed" }) })
	f.replanStep(actMerge)
	if f.mergedHead() != head || len(h.specs) != 0 {
		t.Fatalf("merged %q, want %q, with %d agent runs, want zero", f.mergedHead(), head, len(h.specs))
	}
}

func TestReleasedPrerequisiteApplies(t *testing.T) {
	open := &github.PR{State: "open"}
	for _, tc := range []struct {
		name string
		o    observed
		role string
		want bool
	}{
		{"planner", observed{}, config.RolePlanner, true},
		{"planner with a kept pull request", observed{pr: open}, config.RolePlanner, true},
		{"implementer without a pull request", observed{}, config.RoleImplementer, true},
		{"implementer with an open pull request", observed{pr: open}, config.RoleImplementer, true},
		{"at the generation bound", observed{generation: maxTriageGeneration}, config.RolePlanner, true},
	} {
		tc.o.issue, tc.o.ledger = openIssue(), Ledger{Attempts: stoppedBy(tc.role, blockedNeed)}
		if got := tc.o.releasedPrerequisite() != nil; got != tc.want {
			t.Errorf("%s: applies = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func releasedFixture(t *testing.T, results ...string) (*fixture, *scriptedReviewer) {
	f, h := replanFixture(t, results)
	f.add(github.Issue{Number: 30, State: "closed"})
	f.add(github.Issue{Number: 31})
	f.record(stoppedBy(config.RolePlanner, blockedNeed)...)
	return f, h
}

func TestReleasedPrerequisiteObservation(t *testing.T) {
	t.Run("only the second named issue is open", func(t *testing.T) {
		f, _ := releasedFixture(t)
		if got := f.next(); got.kind != actUnblock {
			t.Fatalf("next = %v (%s), want unblock", got.kind, got.reason)
		}
	})
	t.Run("every named issue closed", func(t *testing.T) {
		f, _ := releasedFixture(t)
		f.add(github.Issue{Number: 31, State: "closed"})
		if got := f.next(); got.kind != actPlan {
			t.Fatalf("next = %v (%s), want plan", got.kind, got.reason)
		}
	})
	t.Run("a number that does not exist counts as closed", func(t *testing.T) {
		f, _ := releasedFixture(t)
		f.record(stoppedBy(config.RolePlanner, &Need{Kind: needPrerequisite, Summary: "Blocked by #99:"})...)
		if got := f.next(); got.kind != actPlan {
			t.Fatalf("next = %v (%s), want plan", got.kind, got.reason)
		}
	})
	t.Run("a blocker GitHub already records", func(t *testing.T) {
		f, _ := releasedFixture(t)
		f.edit(func(st *ghState) { st.Blockers = []github.Issue{{Number: 31, State: "open"}} })
		if got := f.next(); got.kind != actWait || !strings.Contains(got.reason, "blocked by #31") {
			t.Fatalf("next = %v (%s), want wait on #31", got.kind, got.reason)
		}
	})
}

// A released prerequisite can be linked even when the issue cannot run
// ordinary triage. A refused link there must let work continue.
func TestLinkReleasedPrerequisite(t *testing.T) {
	for _, tc := range []struct {
		name       string
		generation int
		cycle      bool
	}{
		{name: "ordinary issue"},
		{name: "generation bound", generation: maxTriageGeneration},
		{name: "cycle at generation bound", generation: maxTriageGeneration, cycle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := releasedFixture(t)
			history := f.ledger()
			f.record(history[:len(history)-1]...)
			f.markOrigin(origin{For: 9, Key: "triage", Generation: tc.generation})
			if tc.cycle {
				f.edit(func(st *ghState) { st.Edges = map[int][]int{31: {7}} })
			}

			f.replanStep(actRelease)
			f.replanStep(actUnblock)
			if tc.cycle {
				if len(f.state().Edges[7]) != 0 || f.document().Ledger.last().Outcome != outcomeRefused {
					t.Fatal("release should record the cycle refusal without linking")
				}
				requireNext(t, f, actPlan)
			} else {
				f.replanStep(actWait)
				if got := f.document().Ledger.last(); got.Outcome != outcomeLinked || !slices.Equal(got.Blockers, []int{31}) {
					t.Fatalf("last attempt = %+v, want the link to #31", got)
				}
				f.edit(func(st *ghState) { st.update(31, func(i *github.Issue) { i.State = "closed" }) })
				requireNext(t, f, actPlan)
			}
			if len(h.specs) != 0 || f.state().Issue.HasLabel(labelActionNeeded) {
				t.Fatal("the release should neither run a model nor hold the issue")
			}
		})
	}
}
