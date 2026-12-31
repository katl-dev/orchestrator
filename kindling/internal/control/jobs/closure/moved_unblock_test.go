package closure

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type plainText struct{}

func (plainText) IssueText(context.Context, issue.Snapshot) (string, error) { return "the issue", nil }
func (plainText) WriteLinkedWork(context.Context, *brief.Brief, int) error  { return nil }
func (plainText) Triageable(issue.Snapshot) bool                            { return true }

var decidedAt = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func closing() issue.Snapshot {
	source := github.Issue{Number: 7, State: "open", Body: "Reports start time."}
	return issue.Snapshot{
		Issue: source,
		Ledger: ledger.Ledger{Attempts: []ledger.Attempt{{
			Role:         config.RoleTriager,
			Outcome:      ledger.OutcomeDone,
			Started:      decidedAt,
			Triage:       &ledger.Triage{Action: ledger.TriageClose, Reason: "The other queue serves this purpose.", Evidence: "The default branch now uses it."},
			TriageTarget: &ledger.TriageTarget{SourceScope: issue.ClosureScope(source)},
		}}},
	}
}

func met() issue.ClosureResult {
	return issue.ClosureResult{
		Verdict: issue.ClosureClose,
		Reason:  "Superseded.",
		Account: []issue.RequirementDisposition{{Quote: "Reports start time.", Disposition: "met", Evidence: "It does."}},
	}
}

// assess runs the job on o, with each turn answered by the next of replies,
// and stores its update in doc.
func assess(t *testing.T, o issue.Snapshot, doc *issue.Document, replies ...string) *jobstest.Context {
	t.Helper()
	c := &jobstest.Context{Answer: jobstest.Replies(replies...)}
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleDesigner: {Profiles: []string{"two/c/low"}}}}
	j := New(func() *config.Config { return cfg }, func() string { return "main" }, plainText{})
	update, err := j.Run(t.Context(), c, o)
	if err != nil {
		t.Fatal(err)
	}
	if err := update.Apply(o.Issue.Number, doc); err != nil {
		t.Fatal(err)
	}
	return c
}

func encoded(t *testing.T, r issue.ClosureResult) string {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Rejects a brief that leaves out the triage finding or the source mode.
func TestBriefAsksForClosureMode(t *testing.T) {
	var doc issue.Document
	c := assess(t, closing(), &doc, encoded(t, met()))

	for _, want := range []string{"closure mode", "The default branch now uses it."} {
		if !strings.Contains(c.Turns[0].Text, want) {
			t.Errorf("brief missing %q:\n%s", want, c.Turns[0].Text)
		}
	}
}

// Rejects asking a designer about an issue that changed since triage.
func TestChangedSourceIsRefusedWithoutARun(t *testing.T) {
	o := closing()
	o.Issue.Body += "\nchanged"
	var doc issue.Document

	c := assess(t, o, &doc)

	if last := doc.Ledger.Last(); len(c.Turns) != 0 || last.Outcome != ledger.OutcomeRefused || !strings.Contains(last.Detail, issue.SourceChanged) {
		t.Errorf("turns = %d, attempt = %+v", len(c.Turns), last)
	}
}

// Rejects closure on an incomplete account, and publishing anything for a run
// that gave no usable answer.
func TestUnusableAssessmentFailsAfterOneRepair(t *testing.T) {
	missing, undecided := met(), met()
	missing.Account[0].Disposition = ""
	undecided.Account[0].Disposition, undecided.Account[0].Evidence = "dropped", ""
	for name, result := range map[string]issue.ClosureResult{"missing disposition": missing, "drop without decision": undecided} {
		t.Run(name, func(t *testing.T) {
			var doc issue.Document
			c := assess(t, closing(), &doc, encoded(t, result), encoded(t, result))

			if last := doc.Ledger.Last(); len(c.Turns) != 2 || last.Outcome != ledger.OutcomeFailed || len(doc.ClosureAssessments) != 0 {
				t.Errorf("turns = %d, attempt = %+v, accounts %v", len(c.Turns), last, doc.ClosureAssessments)
			}
		})
	}
}

// Rejects a failed run that publishes or is taken for an answer.
func TestFailedRunPublishesNothing(t *testing.T) {
	var doc issue.Document

	assess(t, closing(), &doc)

	if last := doc.Ledger.Last(); last.Outcome != ledger.OutcomeFailed || len(doc.ClosureAssessments) != 0 {
		t.Errorf("attempt = %+v, accounts %v", last, doc.ClosureAssessments)
	}
}

// Rejects a second account for a decision, and discarding an answer because a
// failed run's account holds the decision's key.
func TestOneAccountPerDecision(t *testing.T) {
	var doc issue.Document
	key := issue.KeyMarker(issue.KindClosure, ledger.TimeKey(decidedAt))
	issue.AddRecord(&doc.ClosureAssessments, issue.ClosureResult{}, 7, key, "signed out")

	assess(t, closing(), &doc, encoded(t, met()))
	second := met()
	second.Reason = "Another answer."
	assess(t, closing(), &doc, encoded(t, second))

	if len(doc.ClosureAssessments) != 1 {
		t.Fatalf("accounts = %v", doc.ClosureAssessments)
	}
	got := doc.ClosureAssessments[0]
	if got.Value.Reason != "Superseded." || !strings.Contains(got.Display.Body, "Superseded.") {
		t.Errorf("account = %+v, want the first answer's", got)
	}
}
