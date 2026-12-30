package control

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// rejected is a green PR head whose review is the ledger's latest review of
// a head.
func rejected(plan *issue.Plan, history ...ledger.Attempt) observe.Observation {
	var verdict string
	for _, a := range history {
		if a.Role == config.RoleReviewer && !a.Plan {
			verdict = a.Outcome
		}
	}
	return observe.Observation{
		Facts: decide.Facts{
			Snapshot: issue.Snapshot{
				Issue:  decidetest.OpenIssue(),
				PR:     githubtest.OpenPR("h1", true),
				CI:     issue.CISuccess,
				Review: &issue.Review{Head: "h1", Verdict: verdict},
				Ledger: ledger.Ledger{Attempts: history},
				Plan:   plan,
			},
		},
	}
}

// Reject resuming the stale rejection after a diagnosed fix lands, relaxing
// the head's pending CI gate, rewriting the head before its recovery review,
// spending the recovery on an attempt without a verdict, or granting another
// recovery review after a reviewer has returned a verdict.
func TestDiagnosedReviewRejectionResumesWithEarlierApproval(t *testing.T) {
	raw := reviewResultJSON(ledger.OutcomeChanges, blockingAt("a.go", 9, issue.GroundRule, 1))
	invalid := strings.Replace(raw, `"trigger":"ordinary"`, `"trigger":null`, 1)
	h := &scriptedReviewer{results: []string{invalid, invalid, raw, confirmReview(raw)}}
	f, _ := reviewFixture(t, h, false, "")
	// The PR already includes the prerequisite. The running build still
	// lacks it, so recovery must wait for that build as before.
	f.s.config().Self.Sources = []string{"kindling/"}
	f.s.setBuildCommit(f.repo.Run(f.repo.Origin, "rev-parse", "main"))
	merged := f.repo.Commit("main", map[string]string{"kindling/fix.go": "package main\n"}, "correct the cap")
	f.repo.Run(f.repo.Origin, "checkout", issue.BranchName(7))
	f.repo.Run(f.repo.Origin, "rebase", "main")
	head := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.repo.Run(f.repo.Origin, "checkout", "main")
	f.add(github.Issue{Number: 41, State: "closed", StateReason: "completed"})
	f.edit(func(st *githubtest.State) {
		st.PR.Head.SHA = head
		fix := githubtest.OpenPR(merged, false)
		fix.Head.Ref, fix.State = issue.BranchName(41), "closed"
		fix.Merged, fix.MergeCommitSHA = true, merged
		st.OtherPRs = []github.PR{*fix}
	})
	prior := followUpAt("a.go", 9, filingtest.TableDraft())
	prior.Disposition, prior.Capped = reviewpolicy.FollowUp, true
	approval := issue.Review{
		Head: head, Verdict: ledger.OutcomeApprove, Profile: "two/c/low",
		Summary: "Carried approval with a capped follow-up.", Findings: []issue.Finding{prior},
		Carried: &issue.CarriedReview{From: "earlier", Origin: "earlier"},
	}
	block := blockingAt("a.go", 9, issue.GroundRule, 1)
	block.Disposition = reviewpolicy.Block
	rejection := issue.Review{
		Head: head, Verdict: ledger.OutcomeChanges, Profile: "two/c/low",
		Summary: "Erroneous promotion.", Findings: []issue.Finding{block},
	}
	f.seedReview(approval)
	f.seedReview(rejection)
	history := f.postedReviews()

	rejected := ledger.Attempt{Role: config.RoleReviewer, Head: head, Outcome: ledger.OutcomeChanges}
	var exhausted []ledger.Attempt
	for range decidetest.Limits.ReviewRounds {
		exhausted = append(exhausted, decidetest.Impl(ledger.OutcomeDone, head, 1), rejected)
	}
	if count, _ := (ledger.Ledger{Attempts: exhausted}).Rejections(time.Time{}, config.RoleImplementer); count != decidetest.Limits.ReviewRounds {
		t.Fatalf("fixture has %d rejections, want exhausted review rounds", count)
	}
	diagnosis := ledger.Attempt{
		Role: config.RoleDiagnoser, Outcome: ledger.OutcomeDone,
		Triage: &ledger.Triage{Action: ledger.TriageExisting, Reason: "The cap rule promotes a follow-up.", BlockedBy: []int{41}},
	}
	grant := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blockers: []int{41}}
	deferred := append(slices.Clone(exhausted), diagnosis, grant)
	f.record(deferred...)

	if next := f.next(); next.Kind != decide.ActWait || next.WaitStage != "Waiting for build" {
		t.Fatalf("before rebuild = %s (%s), want to wait for the corrected build", next.Kind, next.Reason)
	}
	f.s.setBuildCommit(merged)

	f.record(append(slices.Clone(exhausted), grant)...)
	if next := f.next(); next.Kind != decide.ActImplement {
		t.Errorf("ordinary deferral = %s (%s), want to fix the rejection", next.Kind, next.Reason)
	}
	f.record(append(slices.Clone(deferred), rejected)...)
	if next := f.next(); next.Kind != decide.ActImplement {
		t.Errorf("after spending a fresh review = %s (%s), want to fix the rejection", next.Kind, next.Reason)
	}
	failed := ledger.Attempt{Role: config.RoleReviewer, Head: head, Outcome: ledger.OutcomeFailed}
	for _, tc := range []struct {
		name     string
		attempts []ledger.Attempt
	}{
		{"timeout", []ledger.Attempt{{Role: config.RoleReviewer, Head: head, Outcome: ledger.OutcomeTimeout}}},
		{"abandoned", []ledger.Attempt{{Role: config.RoleReviewer, Head: head, Outcome: ledger.OutcomeAbandoned}}},
		{"low-risk handoff", []ledger.Attempt{{Role: config.RoleRiskyReviewer, Head: head, Outcome: ledger.OutcomeLowRisk}}},
		{"checker failure", []ledger.Attempt{
			{Role: config.RoleReviewer, Head: head, Outcome: ledger.OutcomeFailed, Detail: ledger.CheckerFailedDetail},
			{Role: config.RoleChecker, Head: head, Outcome: ledger.OutcomeFailed},
		}},
	} {
		f.record(append(slices.Clone(deferred), tc.attempts...)...)
		if next := f.next(); next.Kind != decide.ActReview {
			t.Errorf("after %s = %s (%s), want to retry the recovery review", tc.name, next.Kind, next.Reason)
		}
	}
	f.record(append(slices.Clone(deferred), failed, failed)...)
	if next := f.next(); next.Kind != decide.ActEscalate || next.Statement.Cause != ledger.CauseHarness {
		t.Errorf("after repeated harness failures = %s (%s), want the harness failure limit", next.Kind, next.Reason)
	}
	f.record(deferred...)
	o, err := f.s.reader.Read(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if next := derive(o, decidetest.Limits); next.Kind != decide.ActReview {
		t.Fatalf("after rebuild = %s (%s), want a recovery review", next.Kind, next.Reason)
	}
	if o.Review == nil || o.Review.Summary != approval.Summary || !reflect.DeepEqual(o.Reviews, history) {
		t.Fatalf("review = %+v, history = %+v, want the approval in force with history intact", o.Review, o.Reviews)
	}
	for _, tc := range []struct {
		name     string
		conflict bool
		ci       issue.CIState
		behind   bool
	}{
		{"conflicting head", true, issue.CISuccess, true},
		{"failed CI behind main", false, issue.CIFailure, true},
		{"failed CI up to date", false, issue.CIFailure, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recovery := o
			recovery.Conflict, recovery.CI, recovery.Behind = tc.conflict, tc.ci, tc.behind
			if tc.ci == issue.CIFailure {
				recovery.CIFailed = []github.Job{{Name: "Checks", Conclusion: "failure"}}
			}
			if next := derive(recovery, decidetest.Limits); next.Kind != decide.ActReview {
				t.Errorf("derive = %s (%s), want a recovery review", next.Kind, next.Reason)
			}
			if recovery.Review == nil || recovery.Review.Summary != approval.Summary {
				t.Errorf("review = %+v, want the earlier approval", recovery.Review)
			}
		})
	}
	o.CI = issue.CIPending
	if next := derive(o, decidetest.Limits); next.Kind != decide.ActWait {
		t.Errorf("with CI pending = %s (%s), want to wait", next.Kind, next.Reason)
	}

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if last := f.document().Ledger.Last(); last == nil || last.Outcome != ledger.OutcomeFailed {
		t.Fatalf("first recovery attempt = %+v, want a failed reviewer without a verdict", last)
	}
	if reviews := f.postedReviews(); !reflect.DeepEqual(reviews, history) {
		t.Fatalf("failed recovery changed review history: %+v", reviews)
	}
	if next := f.next(); next.Kind != decide.ActReview {
		t.Fatalf("after a failed recovery attempt = %s (%s), want to retry the recovery review", next.Kind, next.Reason)
	}
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 4 {
		t.Fatalf("got %d launches, want failed review and repair, then review and checker", len(h.specs))
	}
	for _, i := range []int{0, 2} {
		briefHas(t, h.specs[i].Brief, []string{approval.Summary, "[1] follow-up"}, []string{"[1] block"})
	}
	reviews := f.postedReviews()
	if len(reviews) != 3 || !reflect.DeepEqual(reviews[:2], history) || reviews[2].Head != head ||
		reviews[2].Verdict != ledger.OutcomeApprove || len(reviews[2].Findings) != 1 ||
		!reviews[2].Findings[0].Capped || reviews[2].Findings[0].Draft == nil {
		t.Fatalf("after recovery = %+v, want the history and corrected approval", reviews)
	}
	if f.state().Issue.HasLabel(issue.LabelActionNeeded) || len(f.statements()) != 0 {
		t.Error("recovery required a maintainer release")
	}
	o, err = f.s.reader.Read(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	o.Conflict = true
	if next := derive(o, decidetest.Limits); next.Kind != decide.ActRebase {
		t.Errorf("conflict after recovery approval = %s (%s), want a rebase", next.Kind, next.Reason)
	}
}

// Reject rechecking instead of reviewing during recovery, or restoring the
// erroneous rejection after a recheck attempt, including an interrupted carry.
func TestDiagnosedReviewRecoveryOnRebasedHead(t *testing.T) {
	raw := reviewResultJSON(ledger.OutcomeChanges, blockingAt("a.go", 9, issue.GroundRule, 1))
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f, earlier := reviewFixture(t, h, false, "")
	lines := f.repo.Run(f.repo.Origin, "show", earlier+":a.go") + "\n"
	head := f.repo.Commit(issue.BranchName(7), map[string]string{"a.go": strings.Replace(lines, "\nline 5\n", "\nline five\n", 1)}, "resolved rebase")
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
	prior := followUpAt("a.go", 9, filingtest.TableDraft())
	prior.Disposition, prior.Capped = reviewpolicy.FollowUp, true
	approval := issue.Review{
		Head: earlier, Verdict: ledger.OutcomeApprove, Profile: "two/c/low",
		Summary: "Earlier capped follow-up.", Findings: []issue.Finding{prior},
	}
	block := blockingAt("a.go", 9, issue.GroundRule, 1)
	block.Disposition = reviewpolicy.Block
	f.seedReview(approval)
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeChanges, Profile: "two/c/low", Findings: []issue.Finding{block}})
	history := f.postedReviews()

	deferred := []ledger.Attempt{
		decidetest.Impl(ledger.OutcomeDone, earlier, 1),
		{Role: config.RoleResolver, Outcome: ledger.OutcomeDone, From: earlier, Head: head},
		{Role: config.RoleRechecker, Outcome: ledger.OutcomeStale, Head: head},
		{Role: config.RoleReviewer, Outcome: ledger.OutcomeChanges, Head: head},
		{Role: config.RoleDiagnoser, Outcome: ledger.OutcomeDone, Triage: &ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{41}}},
		{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blockers: []int{41}},
	}
	f.add(github.Issue{Number: 41, State: "closed", StateReason: "completed"})
	for _, outcome := range []string{ledger.OutcomeHolds, ledger.OutcomeStale, ledger.OutcomeFailed, ledger.OutcomeTimeout, ledger.OutcomeAbandoned} {
		f.record(append(slices.Clone(deferred), ledger.Attempt{Role: config.RoleRechecker, Head: head, Outcome: outcome})...)
		o, err := f.s.reader.Read(context.Background(), 7)
		if err != nil {
			t.Fatal(err)
		}
		if next := derive(o, decidetest.Limits); next.Kind != decide.ActReview {
			t.Errorf("after recheck %s = %s (%s), want a full recovery review", outcome, next.Kind, next.Reason)
		}
		if !o.Rereview || o.Review == nil || o.Review.Head != earlier || o.Review.Verdict != ledger.OutcomeApprove || o.Review.Summary != approval.Summary {
			t.Errorf("after recheck %s: review = %+v, rereview = %t, want recovery with the earlier approval", outcome, o.Review, o.Rereview)
		}
	}
	f.record(append(slices.Clone(deferred), ledger.Attempt{Role: config.RoleRechecker, Head: earlier, Outcome: ledger.OutcomeHolds})...)
	if next := f.next(); next.Kind != decide.ActReview {
		t.Fatalf("after recheck on the ancestor head = %s (%s), want a full recovery review", next.Kind, next.Reason)
	}
	for _, attempt := range []ledger.Attempt{
		{Role: config.RoleRechecker, Head: "unrelated", Outcome: ledger.OutcomeHolds},
		{Role: config.RoleRechecker, Head: head, PlanStarted: time.Unix(1, 0), Outcome: ledger.OutcomeHolds},
	} {
		f.record(append(slices.Clone(deferred), attempt)...)
		if next := f.next(); next.Kind != decide.ActImplement {
			t.Errorf("after recheck on head %s with plan %v = %s (%s), want to fix the rejection", attempt.Head, attempt.PlanStarted, next.Kind, next.Reason)
		}
	}
	f.record(deferred...)
	if next := f.next(); next.Kind != decide.ActReview {
		t.Fatalf("after deferral = %s (%s), want a full recovery review", next.Kind, next.Reason)
	}
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	briefHas(t, h.specs[0].Brief, []string{approval.Summary, "[1] follow-up"}, []string{"[1] block"})
	reviews := f.postedReviews()
	if len(reviews) != 3 || !reflect.DeepEqual(reviews[:2], history) || reviews[2].Head != head ||
		reviews[2].Verdict != ledger.OutcomeApprove || len(reviews[2].Findings) != 1 ||
		!reviews[2].Findings[0].Capped || reviews[2].Findings[0].Draft == nil {
		t.Fatalf("after recovery = %+v, want the history and corrected approval", reviews)
	}
}

// Reject filing through the generic delivery close, losing the author on a
// rebase, grooming a released report, and closing an inconclusive spike.
func TestMergedSpikeObservation(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		releaseCause string
		want         decide.ActionKind
	}{
		{"rebased", "answered", "", decide.ActGroom},
		{"released", "answered", ledger.CauseSpike, decide.ActImplement},
		{"released legacy filing hold", "answered", ledger.CauseDrafts, decide.ActImplement},
		{"inconclusive", "inconclusive", "", decide.ActEscalate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t, "kind/spike")
			pr := githubtest.OpenPR("rebased-head", true)
			pr.State, pr.Merged = "closed", true
			pr.Head.Ref = issue.BranchName(7)
			f.edit(func(st *githubtest.State) { st.PR = pr })
			attempts := []ledger.Attempt{
				decidetest.DoneRow(config.RoleInvestigator, decidetest.WithHead("author-head"), func(a *ledger.Attempt) { a.Answer = tc.answer }),
				decidetest.RebasedRow("author-head", "rebased-head"),
			}
			if tc.releaseCause != "" {
				hold := decidetest.KindlingRow(ledger.OutcomeEscalated, decidetest.WithHead(pr.Head.SHA))
				hold.Statement = &ledger.Statement{Cause: tc.releaseCause}
				attempts = append(attempts, hold, decidetest.KindlingRow(ledger.OutcomeReleased))
			}
			f.record(attempts...)

			got := f.next()
			if tc.want == decide.ActEscalate {
				f.must()
				assertHeld(t, f)
				if f.state().Issue.State != "open" {
					t.Fatal("an inconclusive spike with no follow-ups must stay open")
				}
			}
			if got.Kind != tc.want || tc.want == decide.ActEscalate && (got.Statement == nil || got.Statement.Cause != ledger.CauseSpike) {
				t.Fatalf("action = %+v, want %s", got, tc.want)
			}
		})
	}
}
