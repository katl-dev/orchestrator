package review

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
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

const originalFile = "package delivery\n\nensurePR()\n"

// movedTree removes delivery.go:3 relative to the original review. The
// approval's carried head has no usable evidence at that location.
type movedTree struct {
	*reviewRun
	lineErr error
}

func (m movedTree) LineChanges(_ context.Context, from, head string, paths []string) (gitws.LineChanges, error) {
	if m.lineErr != nil || from != "earlier" || head != "head" || len(paths) != 1 || paths[0] != "delivery.go" {
		return nil, m.lineErr
	}
	return gitws.LineChanges{"delivery.go": {{Old: gitdiff.Range{Path: "delivery.go", Line: 1, Lines: 3}}}}, nil
}

func (m movedTree) BlobLines(ctx context.Context, rev, path string) ([]string, bool, error) {
	if path != "delivery.go" {
		return m.reviewRun.BlobLines(ctx, rev, path)
	}
	if rev != "earlier" {
		return nil, false, nil
	}
	lines := strings.SplitAfter(originalFile, "\n")
	return lines[:len(lines)-1], true, nil
}

func movedRound(t *testing.T, f templateFinding, answers ...string) (*reviewRun, issue.Snapshot) {
	t.Helper()
	prior := recorded(3, issue.SeverityFollowUp)
	prior.Path, prior.Disposition, prior.Capped = "delivery.go", reviewpolicy.FollowUp, true
	r, o := laterRound(t, []issue.Finding{prior}, append([]string{reported(t, f)}, answers...)...)
	o.Review.Verdict = ledger.OutcomeApprove
	return r, o
}

func movedReply(checks, comparisons string) string {
	return strings.TrimSuffix(checks, "}") + `,"moved_failures":` + comparisons + `}`
}

const sameMove = `[{"finding":"1","comparison":"same"}]`

// Reject using the carried head for either the cited file or line survival.
func TestMovedFindingUsesOriginalReviewRevision(t *testing.T) {
	f := carrying(5, 1)
	r, o := movedRound(t, f, movedReply(checked(t, confirming(f)...), sameMove))
	var doc issue.Document
	doc.CarryReview(issue.PushReview{PR: 70, Source: *o.Review, Note: "rebased"}, "carried", "carried")
	o.Review = &doc.PullRequests[70].Reviews[0].Value

	got, _ := r.runWithTree(t, o, movedTree{reviewRun: r})

	if got == nil || got.Verdict != ledger.OutcomeApprove || len(got.Findings) != 1 {
		t.Fatalf("review = %+v, want the capped move", got)
	}
	fd := got.Findings[0]
	if fd.CappedMovedFrom == nil || *fd.CappedMovedFrom != (ledger.Location{Path: "delivery.go", Line: 3}) {
		t.Errorf("moved from = %v, want delivery.go:3", fd.CappedMovedFrom)
	}
	if old := r.asked[1].turn.Files["moved-1.txt"]; old != originalFile {
		t.Errorf("old file = %q, want %q", old, originalFile)
	}
}

// Reject asking the checker to establish a move when Git or the prior cap
// does not support it.
func TestMovedFindingRequiresGitEvidenceAndPriorCap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lineErr error
		capped  bool
	}{
		{name: "uncapped follow-up"},
		{name: "failed line comparison", lineErr: errors.New("missing original commit"), capped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := carrying(5, 1)
			r, o := movedRound(t, f, checked(t, confirming(f)...))
			o.Review.Findings[0].Capped = tc.capped

			got, _ := r.runWithTree(t, o, movedTree{reviewRun: r, lineErr: tc.lineErr})

			if got == nil || got.Verdict != ledger.OutcomeChanges || got.Findings[0].Disposition != reviewpolicy.Block {
				t.Errorf("review = %+v, want the block", got)
			}
			if turn := r.asked[1].turn; turn.Schema != nil || strings.Contains(turn.Text, "moved_failures") {
				t.Error("checker was asked to compare a failure without move evidence")
			}
		})
	}
}

// Reject accepting a missing, repeated, unknown or invalid comparison, or
// dropping the schema and old file during the normal repair turn.
func TestMovedFindingRepairsInvalidComparison(t *testing.T) {
	for _, tc := range []struct {
		name, comparisons, problem string
	}{
		{"omitted", "", "give a comparison for finding 1"},
		{"repeated", `[{"finding":"1","comparison":"same"},{"finding":"1","comparison":"worse"}]`, "give only one entry per candidate"},
		{"unknown", `[{"finding":"2","comparison":"same"}]`, "cite a finding listed for move comparison"},
		{"invalid", `[{"finding":"1","comparison":"probably"}]`, "comparison set to same, worse or unclear"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := carrying(5, 1)
			checks := checked(t, confirming(f)...)
			refused := checks
			if tc.comparisons != "" {
				refused = movedReply(checks, tc.comparisons)
			}
			r, o := movedRound(t, f, refused, movedReply(checks, sameMove))

			got, _ := r.runWithTree(t, o, movedTree{reviewRun: r})

			if len(r.asked) != 3 || got == nil || got.Verdict != ledger.OutcomeApprove {
				t.Fatalf("review = %+v after %d turns, want approval after one repair", got, len(r.asked))
			}
			repair := r.asked[2].turn
			contains(t, repair.Text, movedFailuresField, tc.problem)
			if repair.Session != "s1" || string(repair.Schema) != string(r.asked[1].turn.Schema) || repair.Files["moved-1.txt"] != originalFile {
				t.Error("repair lost the checker session, schema or earlier file")
			}
		})
	}
}

// Reject turning a refuted finding into a follow-up because the comparison
// would have preserved its cap.
func TestMovedFindingCanBeRefuted(t *testing.T) {
	f := carrying(5, 1)
	r, o := movedRound(t, f, movedReply(refutation, sameMove))

	got, _ := r.runWithTree(t, o, movedTree{reviewRun: r})

	if got == nil || got.Verdict != ledger.OutcomeApprove || len(got.Refuted) != 1 || len(got.Findings) != 0 {
		t.Errorf("review = %+v, want approval with the finding refuted", got)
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
