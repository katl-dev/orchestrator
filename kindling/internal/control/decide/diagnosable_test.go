package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func TestDiagnosable(t *testing.T) {
	diagnosis := decidetest.DoneRow(config.RoleDiagnoser)
	diagnosis.Triage = &ledger.Triage{Action: ledger.TriageRetry}
	stopped := decidetest.OperatorStoppedRow(config.RoleDiagnoser)
	released := decidetest.KindlingRow(ledger.OutcomeReleased)
	for _, tt := range []struct {
		name  string
		cause string
		edit  func(*Facts)
		want  bool
	}{
		{"a broken harness", ledger.CauseHarness, nil, true},
		{"a broken harness at the ceiling", ledger.CauseHarness, func(o *Facts) { o.Spend.Outcome = issues.AtCeiling }, false},
		{"a triager's question", ledger.CauseTriage, nil, true},
		{"an attempt's maintainer need", ledger.CauseNeed, nil, false},
		{"a sub-issue dropped", ledger.CauseParent, nil, false},
		{"drafts without an author", ledger.CauseUnassignedDrafts, nil, false},
		{"a spend cap", ledger.CauseSpend, nil, false},
		{"a ceiling hold", ledger.CauseCeiling, nil, false},
		{
			"a second stop",
			ledger.CauseBudget,
			func(o *Facts) {
				o.Ledger.Attempts = []ledger.Attempt{diagnosis, decidetest.EndedRow("", ledger.OutcomeDeferred)}
			},
			false,
		},
		{"a stop after a release", ledger.CauseBudget, func(o *Facts) { o.Ledger.Attempts = []ledger.Attempt{diagnosis, released} }, true},
		{"a diagnosis the operator stopped", ledger.CauseBudget, func(o *Facts) { o.Ledger.Attempts = []ledger.Attempt{stopped} }, true},
		{"the end of a chain of filings", ledger.CauseBudget, func(o *Facts) { o.Generation = MaxTriageGeneration }, false},
		{"a closed issue", ledger.CauseDrafts, func(o *Facts) { o.Issue.State = "closed" }, false},
		{
			"a closure under way",
			ledger.CauseTriage,
			func(o *Facts) {
				o.Ledger.Attempts = []ledger.Attempt{decidetest.TriageRow(ledger.Triage{Action: ledger.TriageClose})}
			},
			false,
		},
	} {
		o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}}
		if tt.edit != nil {
			tt.edit(&o)
		}
		if got := (Rules{}).Diagnosable(o, tt.cause); got != tt.want {
			t.Errorf("%s: diagnosable = %v, want %v", tt.name, got, tt.want)
		}
	}

	if (Rules{NoDiagnoser: true}).Diagnosable(Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}}, ledger.CauseHarness) {
		t.Error("diagnosed without a configured role")
	}
}
