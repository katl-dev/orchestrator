package decide

import (
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/diagnose"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// DiagnosisOrder records the step an ordinary stop interrupts.
func DiagnosisOrder(o Facts, act Action, st ledger.Statement) diagnose.Order {
	return diagnose.Order{Stop: st, Diagnosis: ceilingStop(o, act)}
}

// Diagnosable reports whether a stop for cause is diagnosed before it becomes
// Action needed. An issue gets one diagnosis between releases and the chain of
// issues filed to unblock one another is bounded as triage's is, so a wrong
// diagnosis still reaches the maintainer.
func (r Rules) Diagnosable(o Facts, cause string) bool {
	if o.Ledger.CeilingTriage() != nil || o.Ledger.CeilingRemainder() != nil {
		return false
	}
	if r.NoDiagnoser {
		return false
	}
	if d, _ := o.Ledger.LastDiagnosis(); d != nil && d.Purpose == ledger.PurposeCeilingDiagnosis {
		return false
	}
	switch cause {
	case ledger.CauseHarness:
		if o.Spend.Outcome == issues.AtCeiling {
			return false
		}
	}
	// No model overrules an attempt's maintainer need or another cause that
	// has its own path.
	if OwnsPath(cause) {
		return false
	}
	// A deferral would abandon a closure that is part way through.
	if closure, _ := o.PendingClosure(); closure != nil {
		return false
	}
	return o.Issue.State == "open" && o.Generation < MaxTriageGeneration &&
		!o.Ledger.DiagnosisSpent()
}
