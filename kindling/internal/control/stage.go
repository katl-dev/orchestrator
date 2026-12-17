package control

import (
	"context"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const stagePrefix = "kindling/status/"

// A stage names the selected work even while it waits for a slot.
func prStage(o observed, act action) string {
	switch act.kind {
	case actRecordHold, actNone:
		if o.pr.HasLabel(labelActionNeeded) {
			return ""
		}
		if o.held() {
			return "Action needed"
		}
		return ""
	case actWait:
		if act.waitStage != "" {
			return act.waitStage
		}
		return "Blocked"
	case actAskMerge:
		return "Needs approval"
	case actMerge, actQueue:
		return "Ready to merge"
	case actRebase:
		if o.conflict {
			return "Resolving conflicts"
		}
		return "Rebase"
	case actScout, actArchReview:
		return "Architectural review"
	case actJudgeRisk, actReview, actRecheck:
		return "Review"
	case actFix, actRestoreNits:
		return "Fixing CI"
	case actImplement, actNits, actOpenPR:
		if act.kind != actNits && act.fix == nil {
			return "Updating PR"
		}
		if act.fix != nil && (len(act.fix.ci) > 0 || act.fix.group) {
			return "Fixing CI"
		}
		return "Fixing findings"
	case actTriage, actUnblock, actDiagnose, actAssessClosure, actApplyClosure:
		return "Triage"
	case actPlan, actPlanStop:
		return "Planning"
	default:
		return ""
	}
}

func stageColor(stage string) string {
	switch stage {
	case "Ready to merge", "Queued", "Waiting to merge":
		return "238636"
	case "Needs approval", "Action needed":
		return "d1242f"
	case "Architectural review", "Review":
		return "8250df"
	case "Resolving conflicts", "Rebase", "Fixing CI", "Fixing findings":
		return "ed8b00"
	case "Blocked", "Waiting for build":
		return "656d76"
	default:
		return "0969da"
	}
}

// Add first so a failed update never removes the only visible stage.
// Re-reading the PR settles both writes without replacing unrelated labels.
func (s *Kindling) showStage(ctx context.Context, pr *github.PR, stage string) error {
	want := stagePrefix + stage
	if stage != "" && !pr.HasLabel(want) {
		if err := s.gh.EnsureRepositoryLabel(ctx, want, stageColor(stage)); err != nil {
			return err
		}
		if err := s.gh.AddLabel(ctx, pr.Number, want); err != nil {
			return err
		}
	}
	for _, l := range pr.Labels {
		if strings.HasPrefix(l.Name, stagePrefix) && l.Name != want {
			if err := s.gh.RemoveLabel(ctx, pr.Number, l.Name); err != nil {
				return err
			}
		}
	}
	return nil
}
