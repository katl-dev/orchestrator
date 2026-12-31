package closure

import (
	"errors"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Rejects a job that records a failure it met before it could start.
func TestClosureThatCannotStartRecordsNothing(t *testing.T) {
	source := github.Issue{Number: 7, State: "open"}
	o := issue.Snapshot{
		Issue: source,
		Ledger: ledger.Ledger{Attempts: []ledger.Attempt{{
			Role:         "triager",
			Outcome:      ledger.OutcomeDone,
			Triage:       &ledger.Triage{Action: ledger.TriageClose, Reason: "Done elsewhere.", Evidence: "#9"},
			TriageTarget: &ledger.TriageTarget{SourceScope: issue.ClosureScope(source)},
		}}},
	}
	if decision, _ := o.PendingClosure(); decision == nil {
		t.Fatal("fixture has no pending closure")
	}
	missing := errors.New("no such ref")
	j := New(nil, func() string { return "no-such-ref" }, nil)

	update, err := j.Run(t.Context(), &jobstest.Context{OpenErr: missing}, o)

	if update != nil || !errors.Is(err, missing) {
		t.Errorf("update %+v, err %v; want only the failure to open", update, err)
	}
}
