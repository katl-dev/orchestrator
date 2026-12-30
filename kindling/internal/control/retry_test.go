package control

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// retryFixture scripts one model run per result and fails the named runs.
func retryFixture(t *testing.T, failed []int, results ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	f, h := closureFixture(t, moveQueueRequirements(), false)
	h.results, h.scripts = results, make([]string, len(results))
	for _, i := range failed {
		h.scripts[i] = "exit 1"
	}
	return f, h
}

func (f *fixture) rows() []ledger.Attempt { return f.ledger()[2:] }

func (f *fixture) assertRows(want string) {
	f.t.Helper()
	var got []string
	for _, a := range f.rows() {
		got = append(got, a.Role+"="+a.Outcome)
	}
	if strings.Join(got, " ") != want {
		f.t.Fatalf("rows = %q, want %q", strings.Join(got, " "), want)
	}
}

func (f *fixture) editSource(body string) {
	f.edit(func(st *githubtest.State) { st.Issue.Body = body })
}

func (f *fixture) assertClosed() {
	f.t.Helper()
	if st := f.state(); st.Issue.State != "closed" || st.Issue.StateReason != "not_planned" {
		f.t.Fatalf("the source did not close: %+v, rows %q", st.Issue, f.outcomes())
	}
}

// Rejects a failed run that hands over, takes the decision's account, or is
// taken for an answer, and an answer that is paid for again after a restart.
func TestClosureAssessmentIsAskedAgainAfterAFailedRun(t *testing.T) {
	answer := marshal(t, moveQueueRequirements())
	// The run ends without a result, after spending.
	f, h := retryFixture(t, nil, closeFinding(t), "", answer)
	h.unfinished = []int{1}
	f.replanStep(decide.ActTriage)

	f.replanStep(decide.ActAssessClosure)
	f.assertRows("triager=done designer=failed")
	if n := len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosure))); n != 0 {
		t.Fatalf("a failed run published %d assessments", n)
	}
	assertNotHeld(t, f)

	f.restartReplan()
	f.replanStep(decide.ActAssessClosure)
	f.assertRows("triager=done designer=failed designer=close")
	if failed, good := f.rows()[1], f.rows()[2]; len(failed.Usage) == 0 || len(good.Usage) == 0 {
		t.Fatalf("usage = %v, %v, want each run's own", failed.Usage, good.Usage)
	}

	f.restartReplan()
	f.replanStep(decide.ActApplyClosure)
	f.assertClosed()
	if len(h.specs) != 3 || len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosure))) != 1 {
		t.Fatalf("runs = %d, want 3 with one published assessment: %s", len(h.specs), f.outcomes())
	}
}

// Rejects an unbounded retry, a hold that names the wrong cause, and a release
// that does not grant the assessment afresh.
func TestClosureAssessmentStopsAtTheFailureBoundAndResumes(t *testing.T) {
	answer := marshal(t, moveQueueRequirements())
	f, h := retryFixture(t, []int{1, 2, 3}, closeFinding(t), "", "", "", answer)
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActAssessClosure)
	f.replanStep(decide.ActAssessClosure)

	if next := f.next(); next.Kind != decide.ActEscalate || next.Statement.Cause != ledger.CauseHarness {
		t.Fatalf("next = %s %q after two failed runs, want a harness hold", next.Kind, next.Statement.Cause)
	}
	f.replanStep(decide.ActEscalate)
	assertHeld(t, f)

	// The release grants the bound afresh, and a failure after it counts.
	f.removeLabel(issue.LabelActionNeeded)
	f.replanStep(decide.ActRelease)
	f.replanStep(decide.ActAssessClosure)
	f.replanStep(decide.ActAssessClosure)
	f.replanStep(decide.ActApplyClosure)
	f.assertClosed()
	if len(h.specs) != 5 {
		t.Fatalf("runs = %d, want 5: %s", len(h.specs), f.outcomes())
	}
}

// Rejects discarding an answer because the account an earlier failed run
// published holds the decision's key.
func TestClosureAnswerReplacesAStoredFailedAccount(t *testing.T) {
	answer := marshal(t, moveQueueRequirements())
	f, _ := retryFixture(t, []int{1, 2}, closeFinding(t), "", "", answer)
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActAssessClosure)
	f.replanStep(decide.ActAssessClosure)
	f.replanStep(decide.ActEscalate)
	key := issue.KeyMarker(issue.KindClosure, ledger.TimeKey(f.rows()[0].Started))
	f.seed(func(d *issue.Document) {
		issue.AddRecord(&d.ClosureAssessments, issue.ClosureResult{}, 7, key, "**Closure assessment.**\n\nsigned out")
	})

	f.removeLabel(issue.LabelActionNeeded)
	f.replanStep(decide.ActRelease)
	f.replanStep(decide.ActAssessClosure)
	f.replanStep(decide.ActApplyClosure)
	f.assertClosed()
	if got := f.commentsOn(7, issue.MarkerPrefix(issue.KindClosure)); len(got) != 1 || !strings.Contains(got[0], "superseded") {
		t.Fatalf("published assessment = %q, want the answer's", got)
	}
}

// Rejects handing a changed or incomplete proposal to the maintainer while
// triage can still decide, at either moment it is found, and a refusal loop
// that nothing ends.
func TestClosureOfAChangedIssueReturnsToTriage(t *testing.T) {
	answer := marshal(t, moveQueueRequirements())
	f, h := retryFixture(t, nil, closeFinding(t), closeFinding(t), answer, closeFinding(t))
	f.replanStep(decide.ActTriage)

	f.editSource(closureSource + "\nchanged once")
	f.replanStep(decide.ActAssessClosure)
	f.assertRows("triager=done kindling=refused")
	assertNotHeld(t, f)
	if next := f.next(); next.Kind != decide.ActTriage || decidetest.TriageOf(next.Job).Final || !strings.Contains(next.Reason, "The source issue scope changed after triage.") {
		t.Fatalf("next = %s (%s) final %v, want an ordinary triage told why", next.Kind, next.Reason, decidetest.TriageOf(next.Job).Final)
	}

	// The same condition found by the transfer takes the same route.
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActAssessClosure)
	f.editSource(closureSource + "\nchanged twice")
	f.replanStep(decide.ActApplyClosure)
	f.assertRows("triager=done kindling=refused triager=done designer=close kindling=refused")
	assertNotHeld(t, f)
	next := f.next()
	if next.Kind != decide.ActTriage || !decidetest.TriageOf(next.Job).Final || !strings.Contains(next.Reason, "previous decision (close_issue)") ||
		!strings.HasPrefix(next.Reason, "the implementer stopped") {
		t.Fatalf("next = %s (%s) final %v, want the final triage told why", next.Kind, next.Reason, decidetest.TriageOf(next.Job).Final)
	}

	// The triage allowance ends the loop: a final close is not assessed.
	f.replanStep(decide.ActTriage)
	if next := f.next(); next.Kind != decide.ActEscalate {
		t.Fatalf("next = %s (%s) after a final close, want a hold", next.Kind, next.Reason)
	}
	f.replanStep(decide.ActEscalate)
	assertHeld(t, f)
	if len(h.specs) != 4 || f.state().Issue.State != "open" {
		t.Fatalf("runs = %d, state %s: %s", len(h.specs), f.state().Issue.State, f.outcomes())
	}
}

// Rejects handing an ordinary triage over at its first failed run, spending the
// final grant on the retry, or forgetting why triage was due.
func TestTriageIsAskedAgainAfterAFailedRun(t *testing.T) {
	f, h := retryFixture(t, []int{0}, "", closeFinding(t))
	f.s.config().Limits.Triages = 1
	due := f.next()

	f.replanStep(decide.ActTriage)
	f.assertRows("triager=failed")
	assertNotHeld(t, f)
	if next := f.next(); next.Kind != decide.ActTriage || decidetest.TriageOf(next.Job).Final || next.Reason != due.Reason {
		t.Fatalf("next = %s (%s) final %v, want the same triage (%s)", next.Kind, next.Reason, decidetest.TriageOf(next.Job).Final, due.Reason)
	}
	f.replanStep(decide.ActTriage)
	f.assertRows("triager=failed triager=done")
	why := func(brief string) string {
		_, after, _ := strings.Cut(brief, "## Why it stopped")
		reason, _, _ := strings.Cut(after, "## History")
		return reason
	}
	if len(h.specs) != 2 || why(h.specs[0].Brief) == "" || why(h.specs[1].Brief) != why(h.specs[0].Brief) {
		t.Fatalf("the retry was briefed with another reason")
	}
}

func TestTriageStopsAtTheFailureBound(t *testing.T) {
	f, h := retryFixture(t, []int{0, 1}, "", "")
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActTriage)
	if next := f.next(); next.Kind != decide.ActEscalate || next.Statement.Cause != ledger.CauseHarness {
		t.Fatalf("next = %s %q after two failed runs, want a harness hold", next.Kind, next.Statement.Cause)
	}
	f.replanStep(decide.ActEscalate)
	assertHeld(t, f)
	if len(h.specs) != 2 {
		t.Fatalf("runs = %d, want 2", len(h.specs))
	}
}
