package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
)

// A stage names the selected work even while it waits for a slot.
func prStage(o observe.Observation, act decide.Action) string {
	switch act.Kind {
	case decide.ActRecordHold, decide.ActNone:
		if o.PR != nil && o.PR.HasLabel(issue.LabelActionNeeded) {
			return ""
		}
		if o.Held() {
			return stage.ActionNeeded
		}
		return ""
	case decide.ActWait:
		if act.WaitStage != "" {
			return act.WaitStage
		}
		return stage.Blocked
	case decide.ActAskMerge:
		return stage.NeedsApproval
	case decide.ActMerge, decide.ActQueue, decide.ActRecordInterruption:
		return stage.ReadyToMerge
	case decide.ActRebase:
		if o.Conflict {
			return stage.ResolvingConflicts
		}
		return stage.Rebase
	case decide.ActScout, decide.ActArchReview:
		return stage.ArchitecturalReview
	case decide.ActJudgeRisk, decide.ActReview, decide.ActRecheck:
		return stage.Review
	case decide.ActFix, decide.ActRestoreNits:
		return stage.FixingCI
	case decide.ActImplement, decide.ActNits, decide.ActOpenPR:
		switch {
		case act.Repairs == decide.RepairCI:
			return stage.FixingCI
		case act.Repairs == decide.RepairFindings || act.Kind == decide.ActNits:
			return stage.FixingFindings
		}
		return stage.UpdatingPR
	case decide.ActJudgeRequirement, decide.ActApplyRequirement:
		return stage.RequirementJudgment
	case decide.ActDiagnose:
		return stage.Diagnosis
	case decide.ActTriage, decide.ActUnblock, decide.ActAssessClosure, decide.ActApplyClosure, decide.ActAssessEpicSplit:
		return stage.Triage
	case decide.ActPlan, decide.ActPlanStop:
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
	if ghIssue.State != "open" || ghIssue.HasLabel(issue.LabelActionNeeded) || !s.works.Selects(ghIssue) {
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
