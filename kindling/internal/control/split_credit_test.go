package control

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func splitResults(t *testing.T, count int) []string {
	t.Helper()
	var results []string
	for range count {
		results = append(results, splitPlanResult(t), triageResult(t, ledger.TriageSplit, ""))
	}
	return results
}

func splitPlanResult(t *testing.T) string {
	t.Helper()
	return marshal(t, plannerResult{Status: "stopped", Need: plannerSplitNeed()})
}

func splitTriageStep(f *fixture, final bool) {
	f.t.Helper()
	f.replanStep(decide.ActTriage)
	l := f.document().Ledger
	if got := l.Last(); got.Role != config.RoleTriager || got.Final != final {
		f.t.Fatalf("triage entry = %+v, want final = %v", got, final)
	}
}

func applySplit(f *fixture) int {
	f.t.Helper()
	f.replanStep(decide.ActPlan)
	splitTriageStep(f, false)
	count := len(f.created())
	f.replanStep(decide.ActUnblock)
	parts := f.created()
	if len(parts) != count+1 {
		f.t.Fatalf("filed %d issues, want %d", len(parts), count+1)
	}
	return parts[count].Number
}

func closeSplitPart(f *fixture, part int, reason string) {
	f.edit(func(st *githubtest.State) {
		st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "closed", reason })
	})
}

// Reject spending the triage allowance irrevocably, retaining credits only in
// memory, or losing or duplicating the filing when its completion is replayed.
func TestLandedSplitsAllowThirdPlannerSplit(t *testing.T) {
	for _, scenario := range []string{"steady", "restart before triage", "restart during third split", "first part closes before completion", "legacy singular blocker", "legacy blocker list"} {
		t.Run(scenario, func(t *testing.T) {
			f, h := replanFixture(t, splitResults(t, 3))
			if scenario == "first part closes before completion" {
				f.replanStep(decide.ActPlan)
				splitTriageStep(f, false)
				f.edit(func(st *githubtest.State) { st.Lost, st.FailOn = true, "POST issues" })
				if err := f.reconcile(); err == nil || len(f.created()) != 1 {
					t.Fatalf("expected an interrupted split with a filed part, got %v and %v", err, f.created())
				}
				closeSplitPart(f, f.created()[0].Number, "completed")
				f.replanStep(decide.ActUnblock)
				l := f.document().Ledger
				if blockers := l.Last().RecordedBlockers(); len(blockers) != 0 {
					t.Fatalf("already closed part recorded as a blocker: %v", blockers)
				}
			} else {
				closeSplitPart(f, applySplit(f), "completed")
			}
			second := applySplit(f)
			if scenario == "first part closes before completion" {
				closeSplitPart(f, second, "not_planned")
			} else {
				closeSplitPart(f, second, "completed")
			}
			if scenario == "legacy singular blocker" || scenario == "legacy blocker list" {
				f.seed(func(d *issue.Document) {
					for _, a := range d.Ledger.Attempts {
						if a.Replan == nil {
							continue
						}
						a.Replan.SplitPart = 0
						if scenario == "legacy singular blocker" {
							a.Replan.Blocker, a.Replan.Blockers = a.Replan.Blockers[0], nil
						}
					}
				})
			}

			f.replanStep(decide.ActPlan)
			if scenario == "restart before triage" {
				f.restartReplan()
			}
			splitTriageStep(f, false)
			if scenario == "restart during third split" {
				f.edit(func(st *githubtest.State) { st.Lost, st.FailOn = true, "POST issues/7/dependencies/blocked_by" })
				if err := f.reconcile(); err == nil || len(f.created()) != 3 {
					t.Fatalf("expected an interrupted third filing, got %v and %v", err, f.created())
				}
				f.restartReplan()
			}
			f.replanStep(decide.ActUnblock)
			f.replanStep(decide.ActWait)
			st, parts := f.state(), f.created()
			if len(h.specs) != 6 || f.writes("POST issues") != 3 || len(parts) != 3 || !slices.Contains(st.Edges[7], parts[2].Number) {
				t.Fatalf("calls %d, filed %v, blockers %v, writes %v", len(h.specs), parts, st.Edges[7], st.Writes)
			}
			assertNotHeld(t, f)
			assertNoStatements(t, f)
			if strings.Contains(f.outcomes(), ledger.OutcomeReleased) {
				t.Fatalf("third split should block without a hold or release: labels %v, ledger %s", f.labels(), f.outcomes())
			}
		})
	}
}

func refusedSplitTriage(t *testing.T) string {
	t.Helper()
	return marshal(t, ledger.Triage{Action: ledger.TriageExisting, Reason: "The source is its own blocker.", BlockedBy: []int{7}, Defect: issue.DefectNone})
}

func finalSplitTriage(t *testing.T) string {
	t.Helper()
	return marshal(t, ledger.Triage{Action: ledger.TriageMaintainer, Reason: "The remaining scope needs a decision."})
}

func expectSplitHold(f *fixture) {
	f.t.Helper()
	splitTriageStep(f, true)
	f.replanStep(decide.ActEscalate)
	assertHeld(f.t, f)
}

// Reject credit for an open, dropped, duplicate, deleted or reopened part,
// including when the issue was once observed as completed.
func TestSplitCreditUsesCurrentPartState(t *testing.T) {
	for _, state := range []string{"open", "not_planned", "duplicate", "missing", "reopened"} {
		t.Run(state, func(t *testing.T) {
			results := append(splitResults(t, 1), splitPlanResult(t), refusedSplitTriage(t), finalSplitTriage(t))
			f, _ := replanFixture(t, results)
			part := applySplit(f)
			f.replanStep(decide.ActWait)
			reason := state
			switch state {
			case "open":
				reason = "not_planned"
			case "missing", "reopened":
				reason = "completed"
			}
			closeSplitPart(f, part, reason)
			f.replanStep(decide.ActPlan)
			splitTriageStep(f, false)
			f.replanStep(decide.ActUnblock)
			switch state {
			case "missing":
				f.edit(func(st *githubtest.State) { delete(st.Others, part) })
			case "open", "reopened":
				if next := f.next(); state == "reopened" && (next.Kind != decide.ActTriage || decidetest.TriageOf(next.Job).Final) {
					t.Fatalf("with the part completed, next = %+v, want ordinary triage", next)
				}
				f.edit(func(st *githubtest.State) {
					st.Update(part, func(i *github.Issue) { i.State, i.StateReason = "open", "" })
				})
			}
			expectSplitHold(f)
		})
	}
}

// Reject a missing split part blocking the source before the triage limit,
// when the part has not already been read for credit.
func TestDeletedLastSplitPartDoesNotBlock(t *testing.T) {
	for _, splits := range []int{1, 2} {
		t.Run(fmt.Sprintf("after %d splits", splits), func(t *testing.T) {
			f, _ := replanFixture(t, splitResults(t, splits))
			for range splits - 1 {
				closeSplitPart(f, applySplit(f), "completed")
			}
			part := applySplit(f)
			f.edit(func(st *githubtest.State) { delete(st.Others, part) })
			if next := f.next(); next.Kind != decide.ActPlan {
				t.Fatalf("next = %s (%s), want to resume planning", next.Kind, next.Reason)
			}
		})
	}
}

// Reject forgiving the other attempts, double credit on replay, and credit
// for a landed blocker from a task, design or existing decision.
func TestLandedSplitCreditsOnlyItsOwnAttempt(t *testing.T) {
	for _, action := range []string{ledger.TriageTask, ledger.TriageDesign, ledger.TriageExisting} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%t", action, restart), func(t *testing.T) {
				decision := ledger.Triage{
					Action: action, Title: "Add lease records", Body: filingtest.FormBody("Represent leases.", "the queue records leases."),
					Reason: "The queue needs lease records.", Defect: issue.DefectNone,
				}
				const existing = 30
				if action == ledger.TriageExisting {
					decision.BlockedBy = []int{existing}
				}
				results := append(splitResults(t, 1), splitPlanResult(t), refusedSplitTriage(t), marshal(t, decision), splitPlanResult(t), finalSplitTriage(t))
				f, _ := replanFixture(t, results)
				if action == ledger.TriageExisting {
					f.add(github.Issue{Number: existing, State: "open", Title: "Add lease records"})
				}
				part := applySplit(f)
				closeSplitPart(f, part, "completed")
				if restart {
					f.seed(func(d *issue.Document) { d.Ledger.Attempts = append(d.Ledger.Attempts, *d.Ledger.Last()) })
				}
				f.replanStep(decide.ActPlan)
				splitTriageStep(f, false)
				f.replanStep(decide.ActUnblock) // refused
				splitTriageStep(f, false)
				f.replanStep(decide.ActUnblock) // applies the non-split decision
				blocker := existing
				if action != ledger.TriageExisting {
					parts := f.created()
					if len(parts) != 2 {
						t.Fatalf("expected the split part and a %s issue, got %v", action, parts)
					}
					blocker = parts[1].Number
				}
				f.replanStep(decide.ActWait)
				closeSplitPart(f, blocker, "completed")
				f.replanStep(decide.ActPlan)
				if restart {
					f.restartReplan()
				}
				expectSplitHold(f)
			})
		}
	}
}

// Reject unlimited credit, carrying history across a release, and letting a
// landed split erase an earlier refusal.
func TestLandedSplitCreditCapAndRelease(t *testing.T) {
	results := append(splitResults(t, 6), splitPlanResult(t), finalSplitTriage(t),
		splitPlanResult(t), refusedSplitTriage(t), triageResult(t, ledger.TriageSplit, ""),
		splitPlanResult(t), refusedSplitTriage(t), finalSplitTriage(t))
	f, _ := replanFixture(t, results)
	for range 6 {
		closeSplitPart(f, applySplit(f), "completed")
	}
	f.replanStep(decide.ActPlan)
	expectSplitHold(f)
	if got := len(f.created()); got != 6 {
		t.Fatalf("filed %d parts, want six", got)
	}
	f.removeLabel(issue.LabelActionNeeded)
	f.replanStep(decide.ActRelease)
	f.replanStep(decide.ActPlan)
	splitTriageStep(f, false)
	f.replanStep(decide.ActUnblock) // refused
	splitTriageStep(f, false)
	f.replanStep(decide.ActUnblock) // split
	closeSplitPart(f, f.created()[6].Number, "completed")
	f.replanStep(decide.ActPlan)
	splitTriageStep(f, false)
	f.replanStep(decide.ActUnblock) // refused again
	expectSplitHold(f)
}

// Reject deciding triage from an unavailable reading, or consulting that
// reading at the generation bound, where even two landed parts grant nothing.
func TestLandedSplitObservation(t *testing.T) {
	for _, scenario := range []string{"retry a failed read", "generation bound"} {
		t.Run(scenario, func(t *testing.T) {
			results := append(splitResults(t, 2), splitPlanResult(t))
			if scenario == "generation bound" {
				results = append(results, finalSplitTriage(t))
			} else {
				results = append(results, triageResult(t, ledger.TriageSplit, ""))
			}
			f, h := replanFixture(t, results)
			first := applySplit(f)
			closeSplitPart(f, first, "completed")
			closeSplitPart(f, applySplit(f), "completed")
			f.replanStep(decide.ActPlan)
			failedRead := fmt.Sprintf("GET issues/%d", first)
			f.edit(func(st *githubtest.State) { st.FailOn = failedRead })
			if scenario == "generation bound" {
				f.markOrigin(issue.Origin{For: 9, Key: "lease-format", Generation: decide.MaxTriageGeneration})
				expectSplitHold(f)
				if f.state().FailOn != failedRead {
					t.Fatal("read the earlier part at the generation bound")
				}
				return
			}
			err := f.reconcile()
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("observe split part #%d", first)) {
				t.Fatalf("observe error = %v, want the part read failure", err)
			}
			assertNotHeld(t, f)
			assertNoStatements(t, f)
			if len(h.specs) != 5 {
				t.Fatalf("a failed observation started work or raised a hold: calls %d, ledger %s", len(h.specs), f.outcomes())
			}
			splitTriageStep(f, false)
			f.replanStep(decide.ActUnblock)
			f.replanStep(decide.ActWait)
		})
	}
}
