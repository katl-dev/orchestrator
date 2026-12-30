package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
)

// A stage names the selected work even while it waits for a slot.
func prStage(o Observation, act Action) string {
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
	case ActTriage, ActUnblock, ActAssessClosure, ActApplyClosure, ActAssessEpicSplit:
		return stage.Triage
	case ActPlan, ActPlanStop:
		return stage.Planning
	default:
		return ""
	}
}

// CheckIssueStatus validates the configured issue status mapping at startup, as
// stage.Display.CheckIssueStatus says.
func (s *Kindling) CheckIssueStatus(ctx context.Context) error {
	return s.display.CheckIssueStatus(ctx)
}

// A running job cannot be reconciled for work, but its display can be repaired
// from its admitted stage and current slot claim. Read holds afresh.
func (s *Kindling) showRunningIssueStage(ctx context.Context, n int, shown string) {
	if !s.config().IssueStatus.Enabled() {
		return
	}
	ghIssue, err := s.gh.Issue(ctx, n)
	if err != nil {
		s.log.Warn("observe running issue for status", "issue", n, "err", err)
		return
	}
	if ghIssue.State != "open" || ghIssue.HasLabel(issue.LabelActionNeeded) || !s.Selects(ghIssue) {
		return
	}
	pr, err := s.gh.PRForBranch(ctx, issue.BranchName(n))
	if err != nil {
		s.log.Warn("observe running pull request for status", "issue", n, "err", err)
		return
	}
	if issue.Held(ghIssue, pr) {
		return
	}
	s.display.ShowIssue(ctx, n, shown, s.sched.Snapshot().Slots[n].Claims)
}
