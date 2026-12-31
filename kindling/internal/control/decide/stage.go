package decide

import (
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
)

// ShownStage names the stage of act, the selected work, even while it waits for
// a slot.
func ShownStage(o Facts, act Action) string {
	switch act.Kind {
	case ActRecordHold, ActNone:
		if o.PR != nil && o.PR.HasLabel(issue.LabelActionNeeded) {
			return ""
		}
		if o.Held() {
			return stage.ActionNeeded
		}
		return ""
	case ActWait:
		if act.WaitStage != "" {
			return act.WaitStage
		}
		return stage.Blocked
	case ActAskMerge:
		return stage.NeedsApproval
	case ActMerge, ActQueue, ActRecordInterruption:
		return stage.ReadyToMerge
	case ActRebase:
		if o.Conflict {
			return stage.ResolvingConflicts
		}
		return stage.Rebase
	case ActScout, ActArchReview:
		return stage.ArchitecturalReview
	case ActJudgeRisk, ActReview, ActRecheck:
		return stage.Review
	case ActFix, ActRestoreNits:
		return stage.FixingCI
	case ActImplement, ActNits, ActOpenPR:
		switch {
		case act.Repairs == RepairCI:
			return stage.FixingCI
		case act.Repairs == RepairFindings || act.Kind == ActNits:
			return stage.FixingFindings
		}
		return stage.UpdatingPR
	case ActJudgeRequirement, ActApplyRequirement:
		return stage.RequirementJudgment
	case ActDiagnose:
		return stage.Diagnosis
	case ActTriage, ActUnblock, ActAssessClosure, ActApplyClosure, ActApplyReplacement, ActAssessEpicSplit:
		return stage.Triage
	case ActPlan, ActPlanStop:
		return stage.Planning
	default:
		return ""
	}
}
