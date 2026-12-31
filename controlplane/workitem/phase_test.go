package workitem

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

// This rejects evaluating attempts before a terminal PR state, using records
// for the wrong head, advancing to a later rule while an earlier one holds,
// or letting a terminal PR bypass a dependency wait on newly available work.
func TestCompute(t *testing.T) {
	pr := &PRFact{Number: 42, Head: "a"}
	merged := &PRFact{Number: 42, Head: "a", Merged: true}
	closed := &PRFact{Number: 42, Head: "a", Closed: true}
	open := []controlplane.AttemptRecord{{Generation: 1, State: measures.StateOpen}}
	ended := []controlplane.AttemptRecord{{Generation: 1, State: measures.StateEnded}}
	approve := []Review{{Head: "a", Generation: 3, Verdict: review.Approve}}
	approveWithNit := Review{Head: "a", Generation: 3, Verdict: review.Approve, Dispositions: []review.Disposition{review.Nit}}
	laterApprove := Review{Head: "a", Generation: 4, Verdict: review.Approve}
	laterApproveWithNit := Review{Head: "a", Generation: 4, Verdict: review.Approve, Dispositions: []review.Disposition{review.Nit}}
	source := Review{PR: 42, Head: "old", Generation: 1, Verdict: review.Approve}
	carried := Review{PR: 42, Head: "a", Generation: 2, Verdict: review.Approve, CarriedFrom: 1}
	changes := []Review{{Head: "a", Generation: 3, Verdict: review.Changes}}
	design := []Review{{Head: "a", Generation: 3, Verdict: review.Design}}
	plan := []Plan{{Generation: 1}}
	designRetry := triageDecision{
		Generation: 4,
		Result:     []byte(retryDecision),
		Input:      &controlplane.TriageInput{Stop: "review-3"},
		Progress:   triageProgress{Completed: true},
	}
	stop := []controlplane.AttemptRecord{{
		Grant:      controlplane.Grant{Role: implementer},
		ID:         "stop",
		Generation: 2,
		State:      measures.StateSettled,
		Settlement: measures.SettlementApplied,
		Outcome:    measures.OutcomeStopped,
		Need:       "design",
		Result:     reportStop(t, controlplane.LeaseGrant{Role: implementer}, "design", "").Result.Body,
	}}
	designExisting := designRetry
	designExisting.Result = []byte(`{"action":"existing"}`)
	authorExisting := designExisting
	authorExisting.Input = &controlplane.TriageInput{Stop: stop[0].ID}
	refusedExisting := authorExisting
	refusedExisting.Progress = triageProgress{Superseded: true, Refusal: "The scope changed."}
	named := stop[0]
	named.Need = "prerequisite"
	named.Result = namedStopReport(t, controlplane.LeaseGrant{Role: implementer}).Result.Body
	namedStops := []controlplane.AttemptRecord{named}
	linked := &prerequisiteRound{Stop: named.ID, Linked: true}
	refused := &prerequisiteRound{Stop: named.ID, Refusal: "The dependency endpoint is missing."}
	maintainerDecision := authorExisting
	maintainerDecision.Result = []byte(`{"action":"maintainer"}`)
	journeyStop := named
	journeyStop.JourneyRequestGeneration = 3
	newerAuthor := append([]controlplane.AttemptRecord{stop[0]}, controlplane.AttemptRecord{
		Grant:      controlplane.Grant{Role: implementer},
		ID:         "later",
		Generation: 5,
		State:      measures.StateSettled,
		Settlement: measures.SettlementApplied,
		Outcome:    measures.OutcomeDone,
	})
	for _, tt := range []struct {
		name  string
		facts Facts
		phase Phase
		rule  int
	}{
		{"closed before hold", Facts{IssueClosed: true, Hold: true}, Done, 1},
		{"closed issue before dependencies", Facts{IssueClosed: true, DependencyWaiting: true}, Done, 1},
		{"hold before live attempt or merge", Facts{Hold: true, Attempts: open, PR: merged}, WaitMaintainer, 2},
		{"hold before dependencies", Facts{Hold: true, DependencyWaiting: true}, WaitMaintainer, 2},
		{"merge before open attempt", Facts{PR: merged, Attempts: open}, Done, 3},
		{"merge before dependencies", Facts{PR: merged, DependencyWaiting: true}, Done, 3},
		{"reopen after merge", Facts{PR: merged, ReopenedAfterMerge: true}, Ready, 3},
		{"reopen after merge with dependencies", Facts{PR: merged, ReopenedAfterMerge: true, DependencyWaiting: true}, WaitBlockers, 3},
		{"closed PR before ended attempt", Facts{PR: closed, Attempts: ended}, Ready, 4},
		{"closed PR with dependencies", Facts{PR: closed, DependencyWaiting: true}, WaitBlockers, 4},
		{"open before answer", Facts{Attempts: open, Unanswered: true}, AtWork, 5},
		{"ended", Facts{Attempts: ended}, AtWork, 5},
		{"unacknowledged", Facts{UnackedResult: true}, AtWork, 5},
		{"answer before replan", Facts{Unanswered: true, ReplanPending: true}, WaitAnswer, 6},
		{"replan before blockers", Facts{ReplanPending: true, SplitBlocked: true}, ApplyReplan, 7},
		{"named prerequisites before blockers", Facts{Attempts: namedStops, DependencyWaiting: true}, ToTriage, 7},
		{"unfinished prerequisites before blockers", Facts{Attempts: namedStops, DependencyWaiting: true, prerequisites: &prerequisiteRound{Stop: named.ID}}, ToTriage, 7},
		{"released stop rechecks refused prerequisites", Facts{Attempts: namedStops, prerequisites: refused, releasedStops: []string{named.ID}, lastRelease: time.Unix(1, 0)}, ToTriage, 7},
		{"completed triage leaves the normal wait", Facts{Attempts: namedStops, DependencyWaiting: true, triageDecisions: []triageDecision{authorExisting}}, WaitBlockers, 8},
		{"superseded triage leaves the normal wait", Facts{Attempts: namedStops, DependencyWaiting: true, triageDecisions: []triageDecision{refusedExisting}}, WaitBlockers, 8},
		{"released maintainer decision rechecks prerequisites", Facts{Attempts: namedStops, prerequisites: refused, triageDecisions: []triageDecision{maintainerDecision}, releasedStops: []string{maintainerDecision.holdCause()}, lastRelease: time.Unix(1, 0)}, ToTriage, 7},
		{"linked prerequisites wait for closure", Facts{Attempts: namedStops, DependencyWaiting: true, prerequisites: linked}, WaitBlockers, 8},
		{"linked prerequisites resume the author", Facts{Attempts: namedStops, PR: pr, prerequisites: linked}, ToFix, 15},
		{"released refusal resumes the author", Facts{Attempts: namedStops, PR: pr, prerequisites: refused, releasedStops: []string{named.ID}}, ToFix, 15},
		{"linked prerequisites preserve approval", Facts{Attempts: namedStops, PR: pr, Reviews: approve, ChecksPassed: true, prerequisites: linked}, ReadyToMerge, 16},
		{"journey request does not link prerequisites", Facts{Attempts: []controlplane.AttemptRecord{journeyStop}, journeyRequestGeneration: 3}, ToTriage, 9},
		{"blockers before queue", Facts{PR: pr, SplitBlocked: true, Queued: true}, WaitBlockers, 8},
		{"dependencies before queue", Facts{PR: pr, DependencyWaiting: true, Queued: true}, WaitBlockers, 8},
		{"dependencies before removal", Facts{PR: pr, DependencyWaiting: true, Removal: Removal{Unsettled: true}}, WaitBlockers, 8},
		{"stop before ready on reopen", Facts{PR: merged, ReopenedAfterMerge: true, Attempts: stop}, ToTriage, 9},
		{"stop before ready on PR close", Facts{PR: closed, Attempts: stop}, ToTriage, 9},
		{"closed issue before stop", Facts{IssueClosed: true, Attempts: stop}, Done, 1},
		{"ready after close when stop is released", Facts{PR: closed, Attempts: stop, releasedStops: []string{"stop"}}, Ready, 4},
		{"merge before stop", Facts{PR: merged, Attempts: stop}, Done, 3},
		{"blockers before stop", Facts{PR: pr, SplitBlocked: true, Attempts: stop}, WaitBlockers, 8},
		{"stop before queue", Facts{PR: pr, Queued: true, Attempts: stop}, ToTriage, 9},
		{"released stop lets queue hold", Facts{PR: pr, Queued: true, Attempts: stop, releasedStops: []string{"stop"}}, Queued, 11},
		{"replacement plan before queue", Facts{PR: pr, Queued: true, Replan: Replan{Active: true}}, ToPlan, 10},
		{"first delivery of plan", Facts{PR: pr, Replan: Replan{Active: true, PlanRecorded: true}}, ToImplement, 10},
		{"queue before removal", Facts{PR: pr, Queued: true, Removal: Removal{Unsettled: true}}, Queued, 11},
		{"replan before review stop", Facts{PR: pr, Plans: plan, Reviews: design, Replan: Replan{Active: true}}, ToPlan, 10},
		{"queue before review stop", Facts{PR: pr, Plans: plan, Reviews: design, Queued: true}, Queued, 11},
		{"removal before review stop", Facts{PR: pr, Plans: plan, Reviews: design, Removal: Removal{Unsettled: true}}, SettleRemoval, 12},
		{"unsettled removal", Facts{PR: pr, Removal: Removal{Unsettled: true}}, SettleRemoval, 12},
		{"judged real after settlement", Facts{PR: pr, Removal: Removal{Judged: true, Real: true}}, ToFix, 12},
		{"rebase handover", Facts{PR: pr, Removal: Removal{Handover: true}}, ToFix, 12},
		{"plan by default", Facts{}, ToPlan, 13},
		{"only latest plan can be current", Facts{Plans: []Plan{{Head: "old", Generation: 2}, {Generation: 1}}}, ToPlan, 13},
		{"design before failed checks", Facts{PR: pr, Plans: plan, Reviews: design, ChecksFailed: true}, ToTriage, 14},
		{"design after retry", Facts{PR: pr, Plans: plan, Reviews: design, releasedStops: []string{"review-3"}, triageDecisions: []triageDecision{designRetry}}, ToFix, 15},
		{"design after retry on nit head", Facts{PR: pr, Plans: plan, Reviews: design, releasedStops: []string{"review-3"}, triageDecisions: []triageDecision{designRetry}, NitHead: true}, WaitChecks, 17},
		{"design after existing", Facts{PR: pr, Plans: plan, Reviews: design, releasedStops: []string{"review-3"}, triageDecisions: []triageDecision{designExisting}}, ToFix, 15},
		{"author after existing", Facts{PR: pr, Attempts: stop, releasedStops: []string{"stop"}, triageDecisions: []triageDecision{authorExisting}}, ToFix, 15},
		{"author after existing with approval", Facts{PR: pr, Attempts: stop, Reviews: approve, ChecksPassed: true, releasedStops: []string{"stop"}, triageDecisions: []triageDecision{authorExisting}}, ReadyToMerge, 16},
		{"author after existing on nit head", Facts{PR: pr, Attempts: stop, NitHead: true, releasedStops: []string{"stop"}, triageDecisions: []triageDecision{authorExisting}}, WaitChecks, 17},
		{"author after refused existing", Facts{PR: pr, Attempts: stop, releasedStops: []string{"stop"}, triageDecisions: []triageDecision{refusedExisting}}, ToFix, 15},
		{"newer author after existing", Facts{PR: pr, Attempts: newerAuthor, triageDecisions: []triageDecision{authorExisting}}, WaitChecks, 17},
		{"design after hold release", Facts{PR: pr, Plans: plan, Reviews: design, releasedStops: []string{"review-3"}}, WaitChecks, 17},
		{"review limit", Facts{PR: pr, Plans: plan, Reviews: changes, ReviewRounds: 1}, ToTriage, 14},
		{"unplanned task at review limit", Facts{PR: pr, Reviews: changes, ReviewRounds: 1}, ToPlan, 14},
		{"spike with a code rejection at the review limit", Facts{Spike: true, PR: pr, Reviews: changes, ReviewRounds: 1}, WaitChecks, 17},
		{
			"spike at review limit",
			Facts{
				Spike:        true,
				PR:           pr,
				ReviewRounds: 1,
				Reviews:      []Review{{Head: pr.Head, Generation: 3, Verdict: review.Changes, Spike: true}},
			},
			ToTriage,
			14,
		},
		{
			"spike with design verdict",
			Facts{
				Spike:   true,
				PR:      pr,
				Reviews: []Review{{Head: pr.Head, Generation: 3, Verdict: review.Design, Spike: true}},
			},
			ToTriage,
			14,
		},
		{
			"spike approved after review limit",
			Facts{
				Spike:        true,
				PR:           pr,
				ReviewRounds: 1,
				ChecksPassed: true,
				Reviews: []Review{
					{Head: pr.Head, Generation: 3, Verdict: review.Changes, Spike: true},
					{Head: pr.Head, Generation: 4, Verdict: review.Approve, Spike: true},
				},
			},
			ToTriage,
			14,
		},
		{"released review stop", Facts{PR: pr, Plans: plan, Reviews: changes, ReviewRounds: 1, releasedStops: []string{"review-3"}}, ToFix, 15},
		{"later review after release", Facts{PR: pr, Plans: plan, Reviews: []Review{{Head: "a", Generation: 4, Verdict: review.Changes}}, ReviewRounds: 1, releasedStops: []string{"review-3"}}, ToTriage, 14},
		{"changes", Facts{PR: pr, Reviews: changes}, ToFix, 15},
		{"failed checks before merge", Facts{PR: pr, Reviews: approve, ChecksFailed: true}, ToFix, 15},
		{"blocking journey before merge", Facts{PR: pr, Reviews: approve, ChecksPassed: true, JourneyFix: true}, ToFix, 15},
		{"blocking journey on a nit head", Facts{PR: pr, NitHead: true, JourneyFix: true}, ToFix, 15},
		{"blocking journey while queued", Facts{PR: pr, Queued: true, JourneyFix: true}, Queued, 11},
		{"blocking journey with pending removal", Facts{PR: pr, Removal: Removal{Unsettled: true}, JourneyFix: true}, SettleRemoval, 12},
		{"nit head never to fix", Facts{PR: pr, ChecksFailed: true, NitHead: true}, WaitChecks, 17},
		{"judged flake", Facts{PR: pr, ChecksFailed: true, JudgedFlake: true}, WaitChecks, 17},
		{"approved with checks", Facts{PR: pr, Reviews: approve, ChecksPassed: true}, ReadyToMerge, 16},
		{"pending nits", Facts{PR: pr, Reviews: []Review{approveWithNit}, ChecksPassed: true}, MakeNits, 16},
		{"earlier nit superseded", Facts{PR: pr, Reviews: []Review{approveWithNit, laterApprove}, ChecksPassed: true}, ReadyToMerge, 16},
		{"latest review has a nit", Facts{PR: pr, Reviews: []Review{approve[0], laterApproveWithNit}, ChecksPassed: true}, MakeNits, 16},
		{"waiting for review", Facts{PR: pr, ChecksPassed: true}, WaitChecks, 17},
		{"foreign head", Facts{PR: pr, Reviews: []Review{{Head: "old", Generation: 5, Verdict: review.Approve}}, ChecksPassed: true}, WaitChecks, 17},
		{"carried review", Facts{PR: pr, Reviews: []Review{source}, CarriedReview: &carried, ChecksPassed: true}, ReadyToMerge, 16},
		{"carried review at other class", Facts{PR: pr, risk: riskMarks{Paths: true}, CarriedReview: &approve[0], ChecksPassed: true}, WaitChecks, 17},
		{"direct review at other class blocks carry", Facts{PR: pr, Reviews: []Review{{Head: pr.Head, Generation: 5, Verdict: review.Changes, Risky: true}}, CarriedReview: &approve[0], ChecksPassed: true}, WaitChecks, 17},
		{"current review before carried", Facts{PR: pr, Reviews: changes, CarriedReview: &approve[0], ChecksPassed: true}, ToFix, 15},
		{"highest review generation", Facts{PR: pr, Reviews: append(approve, Review{Head: "a", Generation: 2, Verdict: review.Design}), ChecksPassed: true}, ReadyToMerge, 16},
		{"current plan", Facts{Plans: plan}, ToImplement, 18},
		{"direct task", Facts{NoPlan: true}, Ready, 18},
		{"risk outranks direct mode", Facts{NoPlan: true, risk: riskMarks{Label: true}}, ToPlan, 18},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.facts.ReviewRounds == 0 {
				tt.facts.ReviewRounds = 3
			}
			tt.facts.triageLimit = 2
			if phase, rule := Compute(tt.facts); phase != tt.phase || rule != tt.rule {
				t.Errorf("Compute = (%s, %d), want (%s, %d)", phase, rule, tt.phase, tt.rule)
			}
		})
	}
}

// Only the first rejection and another after an author attempt count, even
// when an answer leaves the head unchanged. A new plan restarts the count.
func TestComputeCountsReviewRoundsByAuthorGeneration(t *testing.T) {
	facts := Facts{
		PR:           &PRFact{Number: 42, Head: "head"},
		ReviewRounds: 2,
		Plans:        []Plan{{Generation: 2}},
		Reviews: []Review{
			{Generation: 7, Head: "head", Verdict: review.Changes},
			{Generation: 1, Head: "old", Verdict: review.Changes},
			{Generation: 3, Head: "head", Verdict: review.Changes},
			{Generation: 6, Head: "head", Verdict: review.Changes},
		},
		Attempts: []controlplane.AttemptRecord{{Generation: 4, Grant: controlplane.Grant{Role: "reviewer"}}},
	}
	if _, rule := Compute(facts); rule != 15 {
		t.Fatalf("rule = %d before an author attempt, want 15", rule)
	}
	facts.Attempts = append(facts.Attempts, controlplane.AttemptRecord{Generation: 5, Grant: controlplane.Grant{Role: debugger}})
	if _, rule := Compute(facts); rule != 14 {
		t.Fatalf("rule = %d after an author attempt, want 14", rule)
	}
	facts.Plans = append(facts.Plans, Plan{Generation: 5, Head: "head"})
	if _, rule := Compute(facts); rule != 15 {
		t.Fatalf("rule = %d in a new plan cycle, want 15", rule)
	}
}

// Reject keying the stop to either the latest review or the first review
// that reached the limit. Only another counted rejection changes its cause.
func TestReviewStopUsesLastCountedRejection(t *testing.T) {
	facts := Facts{
		PR:           &PRFact{Number: 42, Head: "head"},
		ReviewRounds: 2,
		Plans:        []Plan{{Generation: 2}},
		Reviews: []Review{
			{Generation: 3, Head: "head", Verdict: review.Changes},
			{Generation: 6, Head: "head", Verdict: review.Changes},
			{Generation: 7, Head: "head", Verdict: review.Changes},
		},
		Attempts: []controlplane.AttemptRecord{
			{Generation: 5, Grant: controlplane.Grant{Role: debugger}},
		},
	}
	if cause := facts.reviewStop().cause(); cause != "review-6" {
		t.Fatalf("stop cause = %q, want review-6", cause)
	}
	facts.Attempts = append(facts.Attempts, controlplane.AttemptRecord{Generation: 8, Grant: controlplane.Grant{Role: debugger}})
	facts.Reviews = append(facts.Reviews, Review{Generation: 9, Head: "head", Verdict: review.Changes})
	if cause := facts.reviewStop().cause(); cause != "review-9" {
		t.Fatalf("stop cause = %q, want review-9", cause)
	}
}
