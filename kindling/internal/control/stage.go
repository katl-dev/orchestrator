package control

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const stagePrefix = "kindling/status/"

// A stage names the selected work even while it waits for a slot.
func prStage(o observed, act action) string {
	switch act.kind {
	case actRecordHold, actNone:
		if o.pr != nil && o.pr.HasLabel(labelActionNeeded) {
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

type status string

const (
	statusWaiting    status = "waiting"
	statusInProgress status = "in_progress"
	statusInReview   status = "in_review"
	statusDone       status = "done"
)

func boardStatus(stage string) (status, bool) {
	switch stage {
	case "Blocked", "Waiting for build":
		return statusWaiting, true
	case "Planning", "Updating PR", "Fixing CI", "Fixing findings", "Rebase", "Resolving conflicts", "Triage", "Diagnosis":
		return statusInProgress, true
	case "Review", "Architectural review", "Running CI", "Waiting for CI", "Waiting to merge", "Ready to merge", "Queued", "Needs approval":
		return statusInReview, true
	default:
		return "", false
	}
}

// CheckProject validates the optional display and caches its field for the run.
func (s *Kindling) CheckProject(ctx context.Context) error {
	if s.config().Project.Owner == "" {
		return nil
	}
	permissions, err := s.gh.Permissions(ctx)
	if err != nil {
		return err
	}
	if permissions["organization_projects"] != "write" {
		return fmt.Errorf("project is set but the GitHub App lacks the organization permission Projects: Read and write")
	}
	_, err = s.statusField(ctx)
	return err
}

func (s *Kindling) statusField(ctx context.Context) (github.ProjectField, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.projectField.ProjectID != "" {
		return s.projectField, nil
	}
	p := s.config().Project
	field, err := s.gh.ProjectStatusField(ctx, p.Owner, p.Number)
	if err != nil {
		return github.ProjectField{}, err
	}
	options := p.Status.Options()
	for _, key := range slices.Sorted(maps.Keys(options)) {
		if field.Options[options[key]] == "" {
			return github.ProjectField{}, fmt.Errorf("project.status.%s: Status option %q does not exist", key, options[key])
		}
	}
	s.projectField = field
	return field, nil
}

func (s *Kindling) showIssueStatus(ctx context.Context, n int, st status) {
	if s.config().Project.Owner == "" {
		return
	}
	if err := s.updateIssueStatus(ctx, n, st); err != nil {
		s.log.Warn("show issue project status", "issue", n, "err", err)
	}
}

func (s *Kindling) updateIssueStatus(ctx context.Context, n int, st status) error {
	p := s.config().Project
	field, err := s.statusField(ctx)
	if err != nil {
		return err
	}
	want := field.Options[p.Status.Options()[string(st)]]
	item, err := s.gh.ProjectItem(ctx, p.Owner, p.Number, n)
	if err != nil {
		return err
	}
	if item.ItemID == "" {
		item.ItemID, err = s.gh.AddProjectItem(ctx, field.ProjectID, item.ContentID)
		if err != nil {
			return err
		}
	}
	if item.OptionID == want {
		return nil
	}
	return s.gh.SetProjectStatus(ctx, field.ProjectID, item.ItemID, field.FieldID, want)
}

func (s *Kindling) closeIssue(ctx context.Context, n int) error {
	if err := s.gh.CloseIssue(ctx, n); err != nil {
		return err
	}
	s.showIssueStatus(ctx, n, statusDone)
	return nil
}
