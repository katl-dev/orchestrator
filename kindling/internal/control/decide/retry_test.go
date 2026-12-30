package decide

import (
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Rejects reading the assessment by its position: retries, stops and releases
// all put rows between a decision and its answer.
func TestPendingClosureAmongAssessmentRows(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	decision := decidetest.TriageRow(ledger.Triage{Action: ledger.TriageClose}, decidetest.WithStarted(at))
	run := func(outcome string) ledger.Attempt {
		return decidetest.EndedRow(config.RoleDesigner, outcome, func(a *ledger.Attempt) { a.ClosureFor = at })
	}
	failed, stopped, unsure, closed := run(ledger.OutcomeFailed), run(ledger.OutcomeStopped), run(issue.ClosureUnsure), run(issue.ClosureClose)
	ceiling := failed
	ceiling.Purpose = ledger.PurposeCeilingClosure
	held, released := decidetest.KindlingRow(ledger.OutcomeEscalated), decidetest.KindlingRow(ledger.OutcomeReleased)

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
		got := derive(Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: append([]ledger.Attempt{decision}, tc.rows...)}}}, config.Limits{Triages: 2})
		if got.Kind != tc.want {
			t.Errorf("%s: next = %s (%s), want %s", tc.name, got.Kind, got.Reason, tc.want)
		}
	}
	for _, rows := range [][]ledger.Attempt{{unsure, held, released}, {closed, decidetest.KindlingRow(ledger.OutcomeRefused)}} {
		o := Facts{Snapshot: issue.Snapshot{Ledger: ledger.Ledger{Attempts: append([]ledger.Attempt{decision}, slices.Clone(rows)...)}}}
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
		row := decidetest.FailedRow(config.RoleTriager, "signed out", grant)
		got := triaged(Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{row}}}}, config.Limits{Triages: 2})
		if got.Kind != ActEscalate {
			t.Errorf("%s: next = %s (%s), want a hold", name, got.Kind, got.Reason)
		}
	}
}
