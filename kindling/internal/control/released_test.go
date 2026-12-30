package control

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

var blockedNeed = &ledger.Need{
	Kind: ledger.NeedPrerequisite, Summary: "Blocked by #30, #31: both change the queue",
	What: "The queue needs the typed Need.", Why: "The planner cannot change two issues' code.",
}

// stoppedBy is the ledger of a hold that the maintainer released.
func stoppedBy(role string, need *ledger.Need) []ledger.Attempt {
	return []ledger.Attempt{
		stoppedRow(role, *need, withDetail("")),
		triageRow(ledger.Triage{Action: ledger.TriageMaintainer}),
		kindlingRow(ledger.OutcomeEscalated),
		kindlingRow(ledger.OutcomeReleased),
	}
}

func TestDeriveReleasedPrerequisite(t *testing.T) {
	limits := withTriage
	released := func(role string, need *ledger.Need) ledger.Ledger {
		return ledger.Ledger{Attempts: stoppedBy(role, need)}
	}
	replan := new(attemptRow("", func(a *ledger.Attempt) { a.Triage = &ledger.Triage{Action: ledger.TriageChange} }))
	other := &ledger.Need{Kind: ledger.NeedDesign, Summary: "Blocked by #30: x"}

	for _, tc := range []struct {
		name string
		o    Observation
		want ActionKind
	}{
		{"link before planning", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), NamedOpen: []int{30}, Ledger: released(config.RolePlanner, blockedNeed)}}}, ActUnblock},
		{"inside a replan", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Replan: replan, NamedOpen: []int{30}, Ledger: released(config.RolePlanner, blockedNeed)}}}, ActUnblock},
		{"a blocker GitHub records", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), NamedOpen: []int{30}, Ledger: released(config.RolePlanner, blockedNeed)}, BlockedBy: []int{30}}}, ActWait},
		{"one link already recorded", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), NamedOpen: []int{30, 31}, Ledger: released(config.RolePlanner, blockedNeed)}, BlockedBy: []int{30}}}, ActUnblock},
		{"every named issue closed", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: released(config.RolePlanner, blockedNeed)}}}, ActPlan},
		{"another kind of stop", Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: released(config.RolePlanner, other)}}}, ActPlan},
	} {
		got := derive(tc.o, limits)
		if got.Kind != tc.want {
			t.Errorf("%s: %v (%s), want %v", tc.name, got.Kind, got.Reason, tc.want)
		}
	}
}

// Reject treating the release as the end of the link, or waiting after
// the prerequisite has closed.
func TestDeriveReleasedLinkedPrerequisite(t *testing.T) {
	need := prerequisiteNeed(30)
	linked := []ledger.Attempt{
		stoppedRow(config.RoleImplementer, need, withDetail("")),
		{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{30}},
	}
	hold := []ledger.Attempt{
		kindlingRow(ledger.OutcomeEscalated),
		kindlingRow(ledger.OutcomeReleased),
	}
	operatorStop := operatorStoppedRow(config.RoleImplementer)
	pr := githubtest.OpenPR("h1", false)
	for _, tc := range []struct {
		name     string
		pr       *github.PR
		after    []ledger.Attempt
		blockers []int
		want     ActionKind
	}{
		{"open blocker after release", pr, hold, []int{30}, ActWait},
		{"open blocker after two releases and an operator stop", pr, slices.Concat(hold, []ledger.Attempt{operatorStop}, hold), []int{30}, ActWait},
		{"closed blocker after release", pr, hold, nil, ActMerge},
		{"closed blocker without a hold", pr, nil, nil, ActMerge},
		{"open blocker without a pull request", nil, hold, []int{30}, ActWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := Observation{
				Facts: Facts{
					Snapshot: issue.Snapshot{
						Issue:  openIssue(),
						PR:     tc.pr,
						CI:     issue.CISuccess,
						Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
						Ledger: ledger.Ledger{Attempts: slices.Concat(linked, tc.after)},
					},
					BlockedBy: tc.blockers,
				},
			}
			got := derive(o, withTriage)
			if got.Kind != tc.want {
				t.Fatalf("next = %v (%s), want %v", got.Kind, got.Reason, tc.want)
			}
			if tc.want == ActWait && !strings.Contains(got.Reason, "blocked by #30") {
				t.Errorf("wait reason = %q, want blocker #30", got.Reason)
			}
		})
	}
}

// Reject a release that lets reconciliation work on or merge a linked PR
// while the prerequisite is open.
func TestReleasedLinkedPullRequestWaits(t *testing.T) {
	f, h := replanFixture(t, nil)
	need := prerequisiteNeed(30)
	head := f.seedReplan(ledger.OutcomeApprove, stoppedRow(config.RoleImplementer, need, withDetail("")))
	f.add(github.Issue{Number: 30})
	f.replanStep(ActUnblock)
	f.edit(func(st *githubtest.State) {
		st.PR.Labels = append(st.PR.Labels, github.Label{Name: issue.LabelActionNeeded})
	})
	f.replanStep(ActRecordHold)
	f.edit(func(st *githubtest.State) {
		st.PR.Labels = slices.DeleteFunc(st.PR.Labels, func(l github.Label) bool {
			return l.Name == issue.LabelActionNeeded
		})
	})
	f.replanStep(ActRelease)
	f.must()
	f.s.inflight.Wait()
	if didMerge := githubtest.MergeRequested(f.state()); didMerge || len(h.specs) != 0 {
		t.Fatalf("while #30 was open, merged = %t and agent runs = %d", didMerge, len(h.specs))
	}
	requireNext(t, f, ActWait)

	f.edit(func(st *githubtest.State) { st.Update(30, func(i *github.Issue) { i.State = "closed" }) })
	f.replanStep(ActMerge)
	if f.mergedHead() != head || len(h.specs) != 0 {
		t.Fatalf("merged %q, want %q, with %d agent runs, want zero", f.mergedHead(), head, len(h.specs))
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
		if got := f.next(); got.Kind != ActUnblock {
			t.Fatalf("next = %v (%s), want unblock", got.Kind, got.Reason)
		}
	})
	t.Run("every named issue closed", func(t *testing.T) {
		f, _ := releasedFixture(t)
		f.add(github.Issue{Number: 31, State: "closed"})
		if got := f.next(); got.Kind != ActPlan {
			t.Fatalf("next = %v (%s), want plan", got.Kind, got.Reason)
		}
	})
	t.Run("a number that does not exist counts as closed", func(t *testing.T) {
		f, _ := releasedFixture(t)
		f.record(stoppedBy(config.RolePlanner, &ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "Blocked by #99:"})...)
		if got := f.next(); got.Kind != ActPlan {
			t.Fatalf("next = %v (%s), want plan", got.Kind, got.Reason)
		}
	})
	t.Run("a blocker GitHub already records", func(t *testing.T) {
		f, _ := releasedFixture(t)
		f.edit(func(st *githubtest.State) { st.Blockers = []github.Issue{{Number: 31, State: "open"}} })
		if got := f.next(); got.Kind != ActWait || !strings.Contains(got.Reason, "blocked by #31") {
			t.Fatalf("next = %v (%s), want wait on #31", got.Kind, got.Reason)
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
		{name: "generation bound", generation: MaxTriageGeneration},
		{name: "cycle at generation bound", generation: MaxTriageGeneration, cycle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := releasedFixture(t)
			history := f.ledger()
			f.record(history[:len(history)-1]...)
			f.markOrigin(issue.Origin{For: 9, Key: "triage", Generation: tc.generation})
			if tc.cycle {
				f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{31: {7}} })
			}

			f.replanStep(ActRelease)
			f.replanStep(ActUnblock)
			if tc.cycle {
				if len(f.state().Edges[7]) != 0 || f.document().Ledger.Last().Outcome != ledger.OutcomeRefused {
					t.Fatal("release should record the cycle refusal without linking")
				}
				requireNext(t, f, ActPlan)
			} else {
				f.replanStep(ActWait)
				if got := f.document().Ledger.Last(); got.Outcome != ledger.OutcomeLinked || !slices.Equal(got.Blockers, []int{31}) {
					t.Fatalf("last attempt = %+v, want the link to #31", got)
				}
				f.edit(func(st *githubtest.State) { st.Update(31, func(i *github.Issue) { i.State = "closed" }) })
				requireNext(t, f, ActPlan)
			}
			assertNotHeld(t, f)
			if len(h.specs) != 0 {
				t.Fatal("the release should neither run a model nor hold the issue")
			}
		})
	}
}
