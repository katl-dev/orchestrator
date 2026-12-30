package review

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// Rejects storing the refused result, or none, when the repair is accepted.
func TestRepairedFindingIsStored(t *testing.T) {
	f := finding(3)
	invalid := strings.Replace(reported(t, f), `"trigger":"ordinary"`, `"trigger":null`, 1)
	r := newRun(t, invalid, reported(t, f), checked(t, confirming(f)...))

	got, attempts := r.run(t, snapshot())

	if got == nil || len(got.Findings) != 1 || got.Findings[0].Ground != issue.GroundRegression || attempts[0].Outcome != ledger.OutcomeChanges {
		t.Errorf("review = %+v, attempts = %+v, want the repaired finding", got, attempts)
	}
}

// Reject promoting a capped follow-up, or renaming its draft, when it is
// reported again after its approval has been carried to another head.
func TestCarriedReviewKeepsItsCappedFollowUp(t *testing.T) {
	first := finding(9)
	r, o := laterRound(t, []issue.Finding{recorded(2, issue.SeverityBlocking)}, reported(t, first), checked(t, confirming(first)...))
	approval, _ := r.run(t, o)
	if approval.Verdict != ledger.OutcomeApprove || !approval.Findings[0].Capped || approval.Findings[0].Draft == nil {
		t.Fatalf("first later review = %+v, want a capped follow-up with a draft", approval)
	}
	var doc issue.Document
	doc.CarryReview(issue.PushReview{PR: 70, Source: *approval, Note: "rebased"}, "rebased", "carried")
	carried := doc.PullRequests[70].Reviews[0].Value
	again := carrying(9, 1)
	r, o = laterRound(t, nil, reported(t, again), checked(t, confirming(again)...))
	o.Review = &carried

	got, _ := r.run(t, o)

	fd := got.Findings[0]
	if got.Verdict != ledger.OutcomeApprove || fd.Carries != 1 || fd.Disposition != reviewpolicy.FollowUp || !fd.Capped ||
		fd.Draft == nil || fd.Draft.Key != approval.Findings[0].Draft.Key {
		t.Errorf("finding = %+v, want the capped follow-up and its draft", fd)
	}
}

// Rejects capping against a diff the finder never saw.
func TestLaterRoundFinderGetsTheDiffThatCaps(t *testing.T) {
	f := finding(5)
	r, o := laterRound(t, nil, reported(t, f), checked(t, confirming(f)...))

	r.run(t, o)

	if got := r.asked[0].turn; got.Files["changes.patch"] != changedLine5 || !strings.Contains(got.Text, "/launch/changes.patch") {
		t.Errorf("finder turn = %+v, want the changes since the earlier review", got)
	}
}

// Reject leaving a finding the checker corrects to cosmetic, without an edit,
// unsettled or filing it.
func TestCheckerCorrectedNitAwaitsItsEdit(t *testing.T) {
	f := nit(1)
	f.Edit = nil
	reportedAs := f
	reportedAs.Consequence = reviewpolicy.Diagnostics
	r := newRun(t, reported(t, reportedAs), checked(t, confirming(f)...))

	got, _ := r.run(t, snapshot())

	if got.Verdict != ledger.OutcomeApprove || len(got.Findings) != 1 || got.Findings[0].Disposition != reviewpolicy.Nit ||
		got.Nits.Status != issue.NitPending || len(followUpDrafts(got.Findings)) != 0 {
		t.Errorf("review = %+v, want a pending nit without a draft", got)
	}
}

// Reject treating the display severity shared by structure findings as a nit.
func TestStructureFindingLeavesNoNitPending(t *testing.T) {
	f := finding(1)
	f.Question = "structure"
	r := newRun(t, reported(t, f), checked(t, confirming(f)...))

	got, _ := r.run(t, snapshot())

	if got.Verdict != ledger.OutcomeApprove || len(got.Findings) != 1 || got.Findings[0].Disposition != reviewpolicy.Structure || got.Nits.Status != "" {
		t.Errorf("review = %+v, want an approved structure finding and no nits", got)
	}
}

// Reject offering the hand-back to the ordinary reviewer.
func TestOrdinaryReviewerIsNotOfferedLowRisk(t *testing.T) {
	r := newRun(t, reported(t))

	r.run(t, snapshot())

	if r.asked[0].turn.Schema != nil {
		t.Errorf("schema = %s, want the role's own", r.asked[0].turn.Schema)
	}
}

// Reject a first risky-change review that is not told why it is risky.
func TestRiskyReviewBriefsTheMark(t *testing.T) {
	r := newRun(t, reported(t))
	r.cfg.Risk.Label = "risk"
	o := snapshot()
	o.Risk.Label = true

	got, attempts := r.run(t, o)

	if !got.Risky || attempts[0].Role != config.RoleRiskyReviewer {
		t.Errorf("review = %+v by %s, want a risky-change review", got, attempts[0].Role)
	}
	contains(t, r.asked[0].turn.Text, "## Risk", `carries the "risk" label`)
}

// Reject asking a finder before knowing what will check it.
func TestReviewWithoutACheckerProfileAsksNobody(t *testing.T) {
	r := newRun(t)
	delete(r.cfg.Roles, config.RoleChecker)
	get := func() *config.Config { return r.cfg }
	job := New(get, func() string { return "main" }, slog.New(slog.DiscardHandler), judges.New(get), r, r, r, r, r)

	update, err := job.Run(t.Context(), r.Context, snapshot())

	if err == nil || update != nil || len(r.asked) != 0 {
		t.Errorf("update %+v, err %v, %d turns; want an error before any turn", update, err, len(r.asked))
	}
}
