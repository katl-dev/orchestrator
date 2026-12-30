package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
)

// A stage names the selected work even while it waits for a slot.
func prStage(o observed, act action) string {
	switch act.kind {
	case actRecordHold, actNone:
		if o.PR != nil && o.PR.HasLabel(issue.LabelActionNeeded) {
			return ""
		}
		if o.held() {
			return stage.ActionNeeded
		}
		return ""
	case actWait:
		if act.waitStage != "" {
			return act.waitStage
		}
		return stage.Blocked
	case actAskMerge:
		return stage.NeedsApproval
	case actMerge, actQueue, actRecordInterruption:
		return stage.ReadyToMerge
	case actRebase:
		if o.conflict {
			return stage.ResolvingConflicts
		}
		return stage.Rebase
	case actScout, actArchReview:
		return stage.ArchitecturalReview
	case actJudgeRisk, actReview, actRecheck:
		return stage.Review
	case actFix, actRestoreNits:
		return stage.FixingCI
	case actImplement, actNits, actOpenPR:
		switch {
		case act.repairs == repairCI:
			return stage.FixingCI
		case act.repairs == repairFindings || act.kind == actNits:
			return stage.FixingFindings
		}
		return stage.UpdatingPR
	case actJudgeRequirement, actApplyRequirement:
		return stage.RequirementJudgment
	case actDiagnose:
		return stage.Diagnosis
	case actTriage, actUnblock, actAssessClosure, actApplyClosure, actAssessEpicSplit:
		return stage.Triage
	case actPlan, actPlanStop:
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
