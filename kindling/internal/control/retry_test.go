package control

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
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
