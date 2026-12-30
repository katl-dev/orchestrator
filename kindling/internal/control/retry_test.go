package control

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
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
	f.replanStep(ActTriage)

	f.replanStep(ActAssessClosure)
	f.assertRows("triager=done designer=failed")
	if n := len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosure))); n != 0 {
		t.Fatalf("a failed run published %d assessments", n)
	}
	assertNotHeld(t, f)

	f.restartReplan()
	f.replanStep(ActAssessClosure)
	f.assertRows("triager=done designer=failed designer=close")
	if failed, good := f.rows()[1], f.rows()[2]; len(failed.Usage) == 0 || len(good.Usage) == 0 {
		t.Fatalf("usage = %v, %v, want each run's own", failed.Usage, good.Usage)
	}

	f.restartReplan()
	f.replanStep(ActApplyClosure)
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
	f.replanStep(ActTriage)
	f.replanStep(ActAssessClosure)
	f.replanStep(ActAssessClosure)

	if next := f.next(); next.Kind != ActEscalate || next.Statement.Cause != ledger.CauseHarness {
		t.Fatalf("next = %s %q after two failed runs, want a harness hold", next.Kind, next.Statement.Cause)
	}
	f.replanStep(ActEscalate)
	assertHeld(t, f)

	// The release grants the bound afresh, and a failure after it counts.
	f.removeLabel(issue.LabelActionNeeded)
	f.replanStep(ActRelease)
	f.replanStep(ActAssessClosure)
	f.replanStep(ActAssessClosure)
	f.replanStep(ActApplyClosure)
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
	f.replanStep(ActTriage)
	f.replanStep(ActAssessClosure)
	f.replanStep(ActAssessClosure)
	f.replanStep(ActEscalate)
	key := issue.KeyMarker(issue.KindClosure, ledger.TimeKey(f.rows()[0].Started))
	f.seed(func(d *issue.Document) {
		issue.AddRecord(&d.ClosureAssessments, issue.ClosureResult{}, 7, key, "**Closure assessment.**\n\nsigned out")
	})

	f.removeLabel(issue.LabelActionNeeded)
	f.replanStep(ActRelease)
	f.replanStep(ActAssessClosure)
	f.replanStep(ActApplyClosure)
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
	f.replanStep(ActTriage)

	f.editSource(closureSource + "\nchanged once")
	f.replanStep(ActAssessClosure)
	f.assertRows("triager=done kindling=refused")
	assertNotHeld(t, f)
	if next := f.next(); next.Kind != ActTriage || triageOf(next).Final || !strings.Contains(next.Reason, "The source issue scope changed after triage.") {
		t.Fatalf("next = %s (%s) final %v, want an ordinary triage told why", next.Kind, next.Reason, triageOf(next).Final)
	}

	// The same condition found by the transfer takes the same route.
	f.replanStep(ActTriage)
	f.replanStep(ActAssessClosure)
	f.editSource(closureSource + "\nchanged twice")
	f.replanStep(ActApplyClosure)
	f.assertRows("triager=done kindling=refused triager=done designer=close kindling=refused")
	assertNotHeld(t, f)
	next := f.next()
	if next.Kind != ActTriage || !triageOf(next).Final || !strings.Contains(next.Reason, "previous decision (close_issue)") ||
		!strings.HasPrefix(next.Reason, "the implementer stopped") {
		t.Fatalf("next = %s (%s) final %v, want the final triage told why", next.Kind, next.Reason, triageOf(next).Final)
	}

	// The triage allowance ends the loop: a final close is not assessed.
	f.replanStep(ActTriage)
	if next := f.next(); next.Kind != ActEscalate {
		t.Fatalf("next = %s (%s) after a final close, want a hold", next.Kind, next.Reason)
	}
	f.replanStep(ActEscalate)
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

	f.replanStep(ActTriage)
	f.assertRows("triager=failed")
	assertNotHeld(t, f)
	if next := f.next(); next.Kind != ActTriage || triageOf(next).Final || next.Reason != due.Reason {
		t.Fatalf("next = %s (%s) final %v, want the same triage (%s)", next.Kind, next.Reason, triageOf(next).Final, due.Reason)
	}
	f.replanStep(ActTriage)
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
	f.replanStep(ActTriage)
	f.replanStep(ActTriage)
	if next := f.next(); next.Kind != ActEscalate || next.Statement.Cause != ledger.CauseHarness {
		t.Fatalf("next = %s %q after two failed runs, want a harness hold", next.Kind, next.Statement.Cause)
	}
	f.replanStep(ActEscalate)
	assertHeld(t, f)
	if len(h.specs) != 2 {
		t.Fatalf("runs = %d, want 2", len(h.specs))
	}
}

// Rejects reading the assessment by its position: retries, stops and releases
// all put rows between a decision and its answer.
func TestPendingClosureAmongAssessmentRows(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	decision := triageRow(ledger.Triage{Action: ledger.TriageClose}, withStarted(at))
	run := func(outcome string) ledger.Attempt {
		return endedRow(config.RoleDesigner, outcome, func(a *ledger.Attempt) { a.ClosureFor = at })
	}
	failed, stopped, unsure, closed := run(ledger.OutcomeFailed), run(ledger.OutcomeStopped), run(issue.ClosureUnsure), run(issue.ClosureClose)
	ceiling := failed
	ceiling.Purpose = ledger.PurposeCeilingClosure
	held, released := kindlingRow(ledger.OutcomeEscalated), kindlingRow(ledger.OutcomeReleased)

	for _, tc := range []struct {
		name string
		rows []ledger.Attempt
		want ActionKind
	}{
		{"an operator stop asks again", []ledger.Attempt{failed, stopped}, ActAssessClosure},
		{"a stop leaves the failures counted", []ledger.Attempt{failed, stopped, failed}, ActEscalate},
		{"a release resumes a failed assessment", []ledger.Attempt{failed, failed, held, released}, ActAssessClosure},
		{"a failure after a release asks again", []ledger.Attempt{failed, failed, held, released, failed}, ActAssessClosure},
		{"an answer after failures is carried out", []ledger.Attempt{failed, held, released, failed, closed}, ActApplyClosure},
		{"a release resumes a held transfer", []ledger.Attempt{failed, closed, held, released}, ActApplyClosure},
		{"an unsure answer is carried to the maintainer", []ledger.Attempt{unsure}, ActApplyClosure},
		{"the one assessment at the ceiling stands", []ledger.Attempt{ceiling}, ActApplyClosure},
	} {
		got := derive(Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger.Ledger{Attempts: append([]ledger.Attempt{decision}, tc.rows...)}}}}, config.Limits{Triages: 2})
		if got.Kind != tc.want {
			t.Errorf("%s: next = %s (%s), want %s", tc.name, got.Kind, got.Reason, tc.want)
		}
	}
	for _, rows := range [][]ledger.Attempt{{unsure, held, released}, {closed, kindlingRow(ledger.OutcomeRefused)}} {
		o := Observation{Facts: Facts{Snapshot: issue.Snapshot{Ledger: ledger.Ledger{Attempts: append([]ledger.Attempt{decision}, slices.Clone(rows)...)}}}}
		if d, _ := o.PendingClosure(); d != nil {
			t.Errorf("rows %v still carry a closure", rows)
		}
	}
}

// Rejects retrying a triage that is granted once. The spend ceiling's own
// routing would hide that from derive.
func TestGrantedTriageIsNotAskedAgain(t *testing.T) {
	for name, grant := range map[string]func(*ledger.Attempt){
		"final":   func(a *ledger.Attempt) { a.Final = true },
		"ceiling": func(a *ledger.Attempt) { a.Purpose = ledger.PurposeCeilingTriage },
	} {
		row := failedRow(config.RoleTriager, "signed out", grant)
		got := triaged(Observation{Facts: Facts{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{row}}}}}, config.Limits{Triages: 2})
		if got.Kind != ActEscalate {
			t.Errorf("%s: next = %s (%s), want a hold", name, got.Kind, got.Reason)
		}
	}
}
