package control

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

const (
	closureSource      = "Keep the queue observable.\n\n**Done when:**\n\n- Reports start time.\n- Reports elapsed time.\n- Reports retries."
	closureDestination = "Report queue metrics.\n\n**Done when:** Reports queue length."
	closureIntegrated  = "Report queue metrics and timing.\n\n**Done when:**\n\n- Reports queue length.\n- Reports start time.\n- Reports elapsed time."
)

func closeFinding(t *testing.T) string {
	t.Helper()
	return marshal(t, ledger.Triage{Action: ledger.TriageClose, Reason: "The other queue serves this purpose.", Evidence: "The default branch now uses the shared queue.", Defect: issue.DefectNone})
}

func moveQueueRequirements() issue.ClosureResult {
	return issue.ClosureResult{
		Verdict: issue.ClosureClose,
		Reason:  "The shared queue superseded this issue.",
		Account: []issue.RequirementDisposition{
			{Quote: "Keep the queue observable.", Disposition: "met", Evidence: "The shared queue publishes health on the default branch."},
			{Quote: "Reports start time.", Disposition: "moved", Issue: 30},
			{Quote: "Reports elapsed time.", Disposition: "moved", Issue: 30},
			{Quote: "Reports retries.", Disposition: "draft", Draft: "report-retries"},
		},
		Replacements: []issue.ClosureReplacement{{Issue: 30, Revision: tracker.BodyRevision(closureDestination), Body: closureIntegrated}},
		Drafts:       []issue.Draft{{Key: "report-retries", Kind: issue.DraftTask, Title: "Report retries", Body: filingtest.FormBody("Add a retry count.", "Reports retries.")}},
	}
}

func closureFixture(t *testing.T, result issue.ClosureResult, withPR bool, continuation ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	results := append([]string{closeFinding(t), marshal(t, result)}, continuation...)
	f, h := replanFixture(t, results, "test \"$KINDLING_TEST_WORK_MOUNT\" = --ro-bind",
		"test \"$KINDLING_TEST_WORK_MOUNT\" = --ro-bind")
	priorVerdict := ""
	if withPR {
		priorVerdict = ledger.OutcomeDesign
	}
	f.seedReplan(priorVerdict, decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "The queue contract changed.", What: "The queue contract changed."}))
	f.edit(func(st *githubtest.State) { st.Issue.Body = closureSource })
	f.add(github.Issue{Number: 30, Body: closureDestination})
	return f, h
}

// A lost publication response must not rerun the designer or duplicate its display.
func TestClosureRecoversAssessmentAfterLostPublicationResponse(t *testing.T) {
	f, h := closureFixture(t, moveQueueRequirements(), true)
	f.replanStep(decide.ActTriage)
	f.edit(func(st *githubtest.State) { st.FailOn, st.Lost = "POST issues/7/comments", true })
	f.replanStep(decide.ActAssessClosure)
	f.restartReplan()
	f.replanStep(decide.ActApplyClosure)
	if len(h.specs) != 2 || f.state().Issue.State != "closed" || len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosure))) != 1 {
		t.Fatalf("the saved result did not settle the interrupted publication: %s", f.outcomes())
	}
	l := ledger.Ledger{Attempts: f.ledger()}
	// The ledger also recognizes implementer entries as legacy design authors.
	if a := ledger.LastAuthorIn(l.SinceRelease(), config.RoleDesigner); a == nil || a.Role != config.RoleImplementer || a.Outcome != ledger.OutcomeStopped || a.Need == nil || a.Need.Kind != ledger.NeedPrerequisite {
		t.Errorf("last design author = %+v, want the original blocked author", a)
	}
}

// A closure whose source pull request is closed but whose issue is not must
// stay selected after a restart, and finish without asking the designer again.
func TestPendingClosureIsResumedByResync(t *testing.T) {
	f, h := closureFixture(t, moveQueueRequirements(), true)
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActAssessClosure)
	f.edit(func(st *githubtest.State) { st.FailOn, st.Lost = "PATCH pulls/70", true })
	if err := f.reconcile(); err == nil {
		t.Fatal("the reconcile did not observe the lost response")
	}

	f.restartReplan()
	if !f.resyncReplanScheduled() {
		t.Fatal("resync dropped the pending closure")
	}
	f.must()

	if st := f.state(); len(h.specs) != 2 || st.Issue.State != "closed" || st.PR.State != "closed" {
		t.Fatalf("closure did not finish: %s, writes %v", f.outcomes(), st.Writes)
	}
}
