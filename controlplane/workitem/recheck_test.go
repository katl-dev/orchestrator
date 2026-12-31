package workitem

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

const (
	recheckHolds    = `{"verdict":"holds","reason":"The change is identical."}`
	riskLabelConfig = "[risk]\nlabel = \"risk/change\""
)

func (f *reviewFixture) approveHead() controlplane.LeaseGrant {
	f.t.Helper()
	f.reviewPass()
	g := f.grant(reviewer, 1)
	f.endReview(g, noReviewFindings)
	f.reviewPass()
	return g
}

func (f *reviewFixture) rebaseForRecheck(generation int64) controlplane.LeaseGrant {
	f.t.Helper()
	f.moveReviewHead(controlplane.RebaseRole, "rebased")
	f.reviewPass()
	return f.grant(rechecker, generation)
}

// A held recheck must use the source's nits. The carry has no dispositions.
func TestRecheckCarriesNitSettlement(t *testing.T) {
	for _, tc := range []struct {
		name       string
		nit        bool
		generation int64
		phase      Phase
		pr         int
		head       string
	}{
		{name: "no nit", generation: 3, phase: ReadyToMerge, pr: 42, head: "rebased"},
		{name: "verified nit", nit: true, generation: 4, phase: MakeNits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupReview(t)
			if tc.nit {
				_, c := f.beginRound(1, foundNit)
				f.endReview(c, `{"checks":[`+confirmedNit+`]}`)
				f.reviewPass()
			} else {
				f.approveHead()
			}
			recheck := f.rebaseForRecheck(tc.generation)
			f.endReview(recheck, recheckHolds)
			f.reviewPass()
			f.pass()
			f.requireMergeState(tc.phase, tc.pr, tc.head)
		})
	}
}

// A missing source and a source on a different PR both leave nits unsettled.
func TestCarriedApprovalRequiresDirectSourceOnSamePR(t *testing.T) {
	for _, name := range []string{"missing generation", "another pull request"} {
		t.Run(name, func(t *testing.T) {
			f := setupReview(t)
			ctx := t.Context()
			if name == "another pull request" {
				source := Review{Generation: 1, PR: 41, Head: "previous", Verdict: review.Approve}
				if err := RecordReview(ctx, f.store, issueNumber, source); err != nil {
					t.Fatal(err)
				}
			}
			carry := Review{Generation: 2, PR: 42, Head: "head", Verdict: review.Approve, CarriedFrom: 1}
			if err := RecordReview(ctx, f.store, issueNumber, carry); err != nil {
				t.Fatal(err)
			}
			f.pass()
			f.requireMergeState(MakeNits, 0, "")
		})
	}
}

// Reject posting the carry as a round, skipping the new head's check, or
// comparing against the last rebase instead of the head a reviewer judged.
func TestRecheckCarriesOriginalApproval(t *testing.T) {
	f := setupReview(t)
	g, c := f.beginRound(1, foundDefect)
	f.endReview(c, confirmedDefect)
	f.reviewPass()
	patchReads := f.repo.patchReads
	recheck := f.rebaseForRecheck(4)
	if recheck.ReviewedHead != g.StartHead || len(recheck.Files) != 0 || recheck.ResultContext != nil || f.repo.patchReads != patchReads ||
		!strings.Contains(recheck.Brief, g.StartHead) || !strings.Contains(recheck.Brief, recheck.StartHead) ||
		!strings.Contains(recheck.Brief, "Finding 1") || !strings.Contains(recheck.Brief, `"disposition":"`+string(review.ArchitectureFollowUp)+`"`) ||
		strings.Contains(recheck.Brief, "runner.go") {
		t.Fatalf("recheck inputs = %+v", recheck)
	}
	if checks := f.repo.reviewQueuedChecks; len(checks) != 2 || checks[1].Head != recheck.StartHead ||
		checks[1].Status != "queued" || len(f.repo.reviewChecks) != 1 {
		t.Fatalf("queued checks = %+v, concluded checks = %+v", checks, f.repo.reviewChecks)
	}
	f.endReview(recheck, recheckHolds)
	f.reviewPass()
	f.reviewPass()
	f.noGrant()
	f.pass()
	f.phase(ReadyToMerge)
	if checks := f.repo.reviewChecks; len(checks) != 2 || checks[1].Head != recheck.StartHead ||
		checks[1].Conclusion != "success" || !strings.Contains(checks[1].Summary, f.repo.ReviewHTMLURL(42, 1)) ||
		len(f.repo.reviewPosts) != 1 || f.repo.checkWrites != 4 {
		t.Fatalf("check writes = %d, concluded checks = %+v, review posts = %d", f.repo.checkWrites, checks, len(f.repo.reviewPosts))
	}
	rounds := f.recordedRounds()
	if len(rounds) != 2 || rounds[1].CarriedFrom != g.Generation || rounds[1].Generation != recheck.Generation ||
		rounds[1].Head != recheck.StartHead || rounds[1].Verdict != review.Approve || !rounds[1].Concluded {
		t.Fatalf("recorded reviews = %+v", rounds)
	}
	f.moveReviewHead(controlplane.RebaseRole, "rebased-again")
	f.reviewPass()
	next := f.grant(rechecker, 6)
	if next.ReviewedHead != g.StartHead {
		t.Fatalf("second recheck compares against %s, want %s", next.ReviewedHead, g.StartHead)
	}
}

// A carried spike approval must still satisfy the spike criteria, and the
// Re-checker only needs its comparison brief. A task needs its own approval.
func TestRecheckCarriesSpikeApproval(t *testing.T) {
	f := setupReview(t)
	f.repo.liveLabels = map[string]github.Attribution{"spike": {}}
	f.pushReviewHead(controlplane.Grant{Role: investigator, Profile: "fixture/write/medium"}, "authored", spikeResult(spikeFollowUp))
	f.reviewPass()
	g := f.grant(spikeReviewer, 2)
	f.endReview(g, noReviewFindings)
	f.reviewPass()
	recheck := f.rebaseForRecheck(4)
	if recheck.ReviewedHead != g.StartHead || !strings.Contains(recheck.Brief, "Re-check the approval") ||
		strings.Contains(recheck.Brief, "## Investigation") || strings.Contains(recheck.Brief, "fix-it") {
		t.Errorf("recheck brief has the wrong comparison context: %s", recheck.Brief)
	}
	f.endReview(recheck, recheckHolds)
	f.reviewPass()
	f.reviewPass()
	f.noGrant()
	f.pass()
	f.phase(ReadyToMerge)

	f.repo.liveLabels = nil
	f.reviewPass()
	f.grant(reviewer, 5)
}

// Filtering direct reviews by class before picking the latest verdict would
// revive the carry after a risky rejection, on both the head and its rebase.
func TestRecheckDoesNotReviveSupersededApproval(t *testing.T) {
	f := setupReview(t, riskLabelConfig)
	f.approveHead()
	g := f.rebaseForRecheck(3)
	f.endReview(g, recheckHolds)
	f.reviewPass()
	f.repo.prs[0].Labels = []string{"risk/change"}
	_, c := f.beginRound(4, foundDefect)
	f.endReview(c, confirmedBlock())
	f.reviewPass()
	f.repo.prs[0].Labels = nil
	f.pass()
	f.phase(WaitChecks)
	f.reviewPass()
	ordinary := f.grant(reviewer, 6)
	if _, err := f.store.ExpireAttempt(t.Context(), ordinary.ID); err != nil {
		t.Fatal(err)
	}
	f.moveReviewHead(controlplane.RebaseRole, "rebased-again")
	f.reviewPass()
	f.grant(reviewer, 8)
}

// Repeating a recheck on stale or unusable evidence can prevent full review
// indefinitely. Only an environment failure allows a second attempt.
func TestRecheckFallsBackAfterAttempt(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		result     *controlplane.AttemptResult
		outcome    measures.Outcome
		wantRole   string
	}{
		{name: "stale", body: `{"verdict":"stale","reason":"The change now handles empty input."}`, outcome: measures.OutcomeDone, wantRole: reviewer},
		{name: "invalid", body: `{"verdict":"yes","reason":"The change is identical."}`, outcome: measures.OutcomeFailed, wantRole: reviewer},
		{name: "failed", result: &controlplane.AttemptResult{Outcome: measures.OutcomeFailed}, outcome: measures.OutcomeFailed, wantRole: reviewer},
		{name: "expired", wantRole: reviewer},
		{name: "environment failure", result: &controlplane.AttemptResult{Outcome: measures.OutcomeFailed, EnvironmentError: "shell unavailable"}, outcome: measures.OutcomeFailed, wantRole: rechecker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupReview(t)
			f.approveHead()
			g := f.rebaseForRecheck(3)
			switch {
			case tc.body != "":
				f.endReview(g, tc.body)
			case tc.result != nil:
				f.sync(controlplane.AttemptReport{ID: g.ID, Generation: g.Generation, Result: tc.result})
			default:
				if _, err := f.store.ExpireAttempt(t.Context(), g.ID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.outcome != "" {
				f.reviewPass()
				attempt := f.requireState(g, measures.StateSettled)
				if attempt.Outcome != tc.outcome {
					t.Fatalf("recheck outcome = %s, want %s", attempt.Outcome, tc.outcome)
				}
			}
			f.reviewPass()
			f.grant(tc.wantRole, 4)
			if rounds := f.recordedRounds(); len(rounds) != 1 {
				t.Fatalf("recorded reviews = %+v, want only the original approval", rounds)
			}
		})
	}
}

// An approval is eligible to carry only on a rebase, within its plan and
// class, while the original reviewed head is still admitted.
func TestRecheckNeedsEligibleApproval(t *testing.T) {
	for _, scenario := range []string{"new delivery", "rejected head", "new plan", "revoked head", "risky rebase"} {
		t.Run(scenario, func(t *testing.T) {
			f := setupReview(t, riskLabelConfig)
			generation := int64(3)
			if scenario == "rejected head" {
				_, c := f.beginRound(1, foundDefect)
				f.endReview(c, confirmedBlock())
				f.reviewPass()
				generation++
			} else {
				f.approveHead()
			}
			role, want := controlplane.RebaseRole, reviewer
			switch scenario {
			case "new delivery":
				role = implementer
			case "new plan":
				ctx := t.Context()
				plan, err := f.store.GrantAttempt(ctx, controlplane.Grant{Runner: "worker", WorkItem: f.key.ID, Role: planner})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.ExpireAttempt(ctx, plan.ID); err != nil {
					t.Fatal(err)
				}
				if err := RecordPlan(ctx, f.store, issueNumber, Plan{Generation: plan.Generation, Text: "New plan."}); err != nil {
					t.Fatal(err)
				}
				generation++
			case "revoked head":
				f.reviews.material = reviewAdmission{materialSource: fakeMaterial(true), revoked: f.repo.prs[0].HeadOID}
			case "risky rebase":
				f.repo.prs[0].Labels = []string{"risk/change"}
				want = riskyReviewer
			}
			f.moveReviewHead(role, "rebased")
			f.reviewPass()
			f.grant(want, generation)
		})
	}
}

// A check that has already concluded must still follow the class in force.
func TestRecheckCheckFollowsClassAfterCarry(t *testing.T) {
	f := setupReview(t, riskLabelConfig)
	f.approveHead()
	g := f.rebaseForRecheck(3)
	f.endReview(g, recheckHolds)
	f.reviewPass()
	pr := &f.repo.prs[0]
	pr.Labels = []string{"risk/change"}
	f.reviewPass()
	checks := f.repo.reviewQueuedChecks
	if len(checks) != 3 || checks[2].Head != g.StartHead || checks[2].Title != "Review queued (risky)" {
		t.Fatalf("queued checks = %+v", checks)
	}
	pr.Labels = nil
	f.reviewPass()
	f.noGrant()
	if checks := f.repo.reviewChecks; len(checks) != 3 || checks[2] != checks[1] {
		t.Fatalf("restored carry did not reconclude its check: %+v", checks)
	}
	pr.Labels = []string{"risk/change"}
	f.reviewPass()
	f.grant(riskyReviewer, 4)
}

// Settling before the carry write would lose the approval on a failed write
// or a restart between the two operations.
func TestRecheckSettlementWaitsForCarry(t *testing.T) {
	for _, recorded := range []bool{false, true} {
		name := "write conflict"
		if recorded {
			name = "already recorded"
		}
		t.Run(name, func(t *testing.T) {
			f := setupReview(t)
			source := f.approveHead()
			g := f.rebaseForRecheck(3)
			f.endReview(g, recheckHolds)
			f.pass()
			f.requireState(g, measures.StateEnded)
			ctx := t.Context()
			if recorded {
				if err := RecordReview(ctx, f.store, issueNumber, Review{
					Generation:  g.Generation,
					PR:          42,
					Head:        g.StartHead,
					Verdict:     review.Approve,
					CarriedFrom: source.Generation,
				}); err != nil {
					t.Fatal(err)
				}
				f.reviews = reviewController{f.reconciler}
				f.reviewPass()
				f.requireState(g, measures.StateSettled)
				if rounds := f.recordedRounds(); len(rounds) != 2 || rounds[1].CarriedFrom != source.Generation {
					t.Fatalf("recorded reviews after replay = %+v", rounds)
				}
			} else {
				// Reserve the row without the record step to force a revision conflict.
				if _, err := f.store.Write(ctx, reviewKey(f.key, g.Generation), controlplane.Change{Data: json.RawMessage(`{}`)}); err != nil {
					t.Fatal(err)
				}
				if _, err := f.reviews.reconcile(ctx, f.key); !errors.Is(err, controlplane.ErrConflict) {
					t.Fatalf("conflicting carry write = %v, want a revision conflict", err)
				}
				f.requireState(g, measures.StateEnded)
			}
		})
	}
}

// Both turns report usage, but only the writer of the pushed head affects the recheck.
func TestRecheckProfileDiffersFromRebaseWriter(t *testing.T) {
	for _, tc := range []struct {
		name, profile, model string
		price                float64
		folded               bool
	}{
		{"folded repair", "alternate/plan/low", "fallback-model", 4, true},
		{"discarded repair", "fixture/plan/high", "plan-model", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupReview(t)
			f.approveHead()
			f.moveRebasedReviewHead("rebased", tc.folded,
				controlplane.TurnGrant{Role: resolver, Profile: "alternate/plan/low"},
				controlplane.TurnGrant{Role: fixer, Profile: "fixture/write/medium"})
			f.reviewPass()
			f.requireProfile(f.grant(rechecker, 3), tc.profile, tc.model, agent.Price{Input: tc.price})
		})
	}
}

// An already observed head needs no additional queued writes. Closed issues
// and pull requests must never start a new check.
func TestReviewQueuesNewOpenHeadsOnce(t *testing.T) {
	f := setupReview(t)
	for _, head := range []string{"first", "second"} {
		f.repo.prs[0].HeadOID = head
		f.reviewPass()
		f.reviewPass()
	}
	f.repo.prs[0].HeadOID, f.repo.prs[0].State = "closed-pr", "CLOSED"
	f.reviewPass()
	f.repo.prs[0].HeadOID, f.repo.prs[0].State = "closed-issue", "OPEN"
	f.repo.cachedState = "CLOSED"
	f.reviewPass()
	if checks := f.repo.reviewQueuedChecks; len(checks) != 2 || checks[0].Head != "first" || checks[1].Head != "second" {
		t.Fatalf("queued checks = %+v", checks)
	}
}

// A rejected source publication must leave the carried head queued even
// though the approval is already usable by the WorkItem.
func TestRecheckWaitsForSourceReviewURL(t *testing.T) {
	f := setupReview(t)
	f.reviewPass()
	source := f.grant(reviewer, 1)
	f.endReview(source, noReviewFindings)
	refused := &github.StatusError{Status: 422}
	f.repo.reviewPostErr = refused
	ctx := t.Context()
	publish := func() {
		t.Helper()
		if _, err := f.reviews.reconcile(ctx, f.key); !errors.Is(err, refused) {
			t.Fatalf("source review publication = %v, want %v", err, refused)
		}
	}
	publish()
	f.moveReviewHead(controlplane.RebaseRole, "rebased")
	publish()
	g := f.grant(rechecker, 3)
	f.endReview(g, recheckHolds)
	publish()
	f.requireState(g, measures.StateSettled)
	f.pass()
	f.phase(ReadyToMerge)
	if checks := f.repo.reviewQueuedChecks; len(checks) != 2 || checks[1].Head != g.StartHead || len(f.repo.reviewChecks) != 0 {
		t.Fatalf("queued checks = %+v, concluded checks = %+v", checks, f.repo.reviewChecks)
	}
}
