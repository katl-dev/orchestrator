package control

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject a release that lets reconciliation work on or merge a linked PR
// while the prerequisite is open.
func TestReleasedLinkedPullRequestWaits(t *testing.T) {
	f, h := replanFixture(t, nil)
	need := decidetest.PrerequisiteNeed(30)
	head := f.seedReplan(ledger.OutcomeApprove, decidetest.StoppedRow(config.RoleImplementer, need, decidetest.WithDetail("")))
	f.add(github.Issue{Number: 30})
	f.replanStep(decide.ActUnblock)
	f.edit(func(st *githubtest.State) {
		st.PR.Labels = append(st.PR.Labels, github.Label{Name: issue.LabelActionNeeded})
	})
	f.replanStep(decide.ActRecordHold)
	f.edit(func(st *githubtest.State) {
		st.PR.Labels = slices.DeleteFunc(st.PR.Labels, func(l github.Label) bool {
			return l.Name == issue.LabelActionNeeded
		})
	})
	f.replanStep(decide.ActRelease)
	f.must()
	f.s.inflight.Wait()
	if didMerge := githubtest.MergeRequested(f.state()); didMerge || len(h.specs) != 0 {
		t.Fatalf("while #30 was open, merged = %t and agent runs = %d", didMerge, len(h.specs))
	}
	requireNext(t, f, decide.ActWait)

	f.edit(func(st *githubtest.State) { st.Update(30, func(i *github.Issue) { i.State = "closed" }) })
	f.replanStep(decide.ActMerge)
	if f.mergedHead() != head || len(h.specs) != 0 {
		t.Fatalf("merged %q, want %q, with %d agent runs, want zero", f.mergedHead(), head, len(h.specs))
	}
}

func releasedFixture(t *testing.T, results ...string) (*fixture, *scriptedReviewer) {
	f, h := replanFixture(t, results)
	f.add(github.Issue{Number: 30, State: "closed"})
	f.add(github.Issue{Number: 31})
	f.record(decidetest.StoppedBy(config.RolePlanner, decidetest.BlockedNeed)...)
	return f, h
}

func TestReleasedPrerequisiteObservation(t *testing.T) {
	t.Run("only the second named issue is open", func(t *testing.T) {
		f, _ := releasedFixture(t)
		if got := f.next(); got.Kind != decide.ActUnblock {
			t.Fatalf("next = %v (%s), want unblock", got.Kind, got.Reason)
		}
	})
	t.Run("every named issue closed", func(t *testing.T) {
		f, _ := releasedFixture(t)
		f.add(github.Issue{Number: 31, State: "closed"})
		if got := f.next(); got.Kind != decide.ActPlan {
			t.Fatalf("next = %v (%s), want plan", got.Kind, got.Reason)
		}
	})
	t.Run("a number that does not exist counts as closed", func(t *testing.T) {
		f, _ := releasedFixture(t)
		f.record(decidetest.StoppedBy(config.RolePlanner, &ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "Blocked by #99:"})...)
		if got := f.next(); got.Kind != decide.ActPlan {
			t.Fatalf("next = %v (%s), want plan", got.Kind, got.Reason)
		}
	})
	t.Run("a blocker GitHub already records", func(t *testing.T) {
		f, _ := releasedFixture(t)
		f.edit(func(st *githubtest.State) { st.Blockers = []github.Issue{{Number: 31, State: "open"}} })
		if got := f.next(); got.Kind != decide.ActWait || !strings.Contains(got.Reason, "blocked by #31") {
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
		{name: "generation bound", generation: decide.MaxTriageGeneration},
		{name: "cycle at generation bound", generation: decide.MaxTriageGeneration, cycle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := releasedFixture(t)
			history := f.ledger()
			f.record(history[:len(history)-1]...)
			f.markOrigin(issue.Origin{For: 9, Key: "triage", Generation: tc.generation})
			if tc.cycle {
				f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{31: {7}} })
			}

			f.replanStep(decide.ActRelease)
			f.replanStep(decide.ActUnblock)
			if tc.cycle {
				if len(f.state().Edges[7]) != 0 || f.document().Ledger.Last().Outcome != ledger.OutcomeRefused {
					t.Fatal("release should record the cycle refusal without linking")
				}
				requireNext(t, f, decide.ActPlan)
			} else {
				f.replanStep(decide.ActWait)
				if got := f.document().Ledger.Last(); got.Outcome != ledger.OutcomeLinked || !slices.Equal(got.Blockers, []int{31}) {
					t.Fatalf("last attempt = %+v, want the link to #31", got)
				}
				f.edit(func(st *githubtest.State) { st.Update(31, func(i *github.Issue) { i.State = "closed" }) })
				requireNext(t, f, decide.ActPlan)
			}
			assertNotHeld(t, f)
			if len(h.specs) != 0 {
				t.Fatal("the release should neither run a model nor hold the issue")
			}
		})
	}
}
