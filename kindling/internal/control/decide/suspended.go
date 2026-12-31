package decide

import "github.com/katl-dev/orchestrator/kindling/internal/control/ledger"

// SavedWork is what a step does to the issue's suspended run.
type SavedWork int

const (
	KeepSaved SavedWork = iota
	// RetireSaved settles the run and takes the step from the settled ledger.
	RetireSaved
	// RetireAndRequeue settles the run and leaves the step to a fresh pass.
	RetireAndRequeue
)

// Retires reports what act does to saved, the suspended run if there is one.
func Retires(o Facts, act Action) SavedWork {
	saved := o.Suspended
	if saved == nil {
		return KeepSaved
	}
	if act.Kind != ActNone && act.Kind != ActRecordHold {
		for _, entry := range saved.Attempts {
			if d := entry.Attempt.CeilingDiagnosis; d != nil && (d.Early || !o.MatchesDiagnosisScope(*d)) {
				return RetireAndRequeue
			}
		}
	}
	// Restricted triage cannot adopt an ordinary triager's saved run, even on
	// the same head. Settle that identity before admission.
	if act.Restricted && len(saved.Attempts) > 0 && saved.Attempts[0].Attempt.Purpose != ledger.PurposeCeilingTriage {
		return RetireAndRequeue
	}
	switch act.Kind {
	case ActEscalate:
		if act.Statement.Cause == ledger.CauseSpend || act.Statement.Cause == ledger.CauseCeiling {
			return RetireSaved
		}
	case ActFileDrafts, ActGroom:
		// Filing may still need the diagnosis that suspended during filing.
		if saved.Kind != "diagnosis" {
			return RetireSaved
		}
	case ActMerge, ActQueue, ActCloseMet, ActCloseParent, ActApplyClosure, ActApplyReplacement:
		return RetireSaved
	}
	return KeepSaved
}
