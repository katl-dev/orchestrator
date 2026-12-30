package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func TestPushFailureBreaksHarnessStreak(t *testing.T) {
	failed := decidetest.FailedImpl("", 0)
	o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{failed, failed}}}}
	if got := derive(o, decidetest.TriageLimits); got.Kind != ActEscalate || got.Statement.Cause != ledger.CauseHarness {
		t.Fatalf("two harness failures = %+v, want harness hold", got)
	}

	o.Ledger.Attempts = []ledger.Attempt{failed, decidetest.KindlingRow(ledger.OutcomePushFailed, decidetest.WithHead("missed")), failed}
	if got := derive(o, decidetest.TriageLimits); got.Kind != ActImplement {
		t.Errorf("harness failures around a rejected push = %v (%s), want implement", got.Kind, got.Reason)
	}
}
