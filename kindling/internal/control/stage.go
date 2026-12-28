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
	case actMerge, actQueue, actRecordInterruption:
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
	case actJudgeRequirement, actApplyRequirement:
		return "Requirement judgment"
	case actDiagnose:
		return "Diagnosis"
	case actTriage, actUnblock, actAssessClosure, actApplyClosure, actAssessEpicSplit:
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
	case "Planning", "Updating PR", "Fixing CI", "Fixing findings", "Rebase", "Resolving conflicts", "Triage", "Diagnosis", "Requirement judgment":
		return statusInProgress, true
	case "Review", "Architectural review", "Running CI", "Waiting for CI", "Waiting to merge", "Ready to merge", "Queued", "Needs approval":
		return statusInReview, true
	default:
		return "", false
	}
}

// CheckIssueStatus validates the mapping when the preview API is available.
// An API error only delays the display; a successful lookup with invalid
// options is a configuration error.
func (s *Kindling) CheckIssueStatus(ctx context.Context) error {
	if !s.config().IssueStatus.Enabled() {
		return nil
	}
	s.issueStatusMu.Lock()
	defer s.issueStatusMu.Unlock()
	if s.issueStatusIDs != nil {
		return nil
	}
	statuses, err := s.gh.PlanningStatuses(ctx)
	if err != nil {
		s.log.Warn("read issue statuses", "err", err)
		return nil
	}
	options := s.config().IssueStatus.Options()
	ids := make(map[status]string, len(options))
	for _, key := range slices.Sorted(maps.Keys(options)) {
		var match github.PlanningStatus
		for _, candidate := range statuses {
			if candidate.Name == options[key] {
				match = candidate
				break
			}
		}
		if match.ID == "" {
			return fmt.Errorf("issue_status.%s: status %q does not exist", key, options[key])
		}
		if match.Category.State != "OPEN" {
			return fmt.Errorf("issue_status.%s: status %q must have an open category", key, options[key])
		}
		ids[status(key)] = match.ID
	}
	s.issueStatusIDs = ids
	return nil
}

func (s *Kindling) showIssueStatus(ctx context.Context, n int, st status) {
	if !s.config().IssueStatus.Enabled() || st == statusDone {
		return
	}
	if err := s.updateIssueStatus(ctx, n, st); err != nil {
		s.log.Warn("show issue status", "issue", n, "err", err)
	}
}

func (s *Kindling) updateIssueStatus(ctx context.Context, n int, st status) error {
	if err := s.CheckIssueStatus(ctx); err != nil {
		return err
	}
	s.issueStatusMu.Lock()
	want := s.issueStatusIDs[st]
	s.issueStatusMu.Unlock()
	if want == "" {
		return nil
	}
	return s.gh.SetIssueStatus(ctx, n, want)
}

// hasSlotClaimLocked reports a running job waiting to acquire a slot.
func (s *Kindling) hasSlotClaimLocked(n int) bool {
	return slices.ContainsFunc(s.claims, func(c *claim) bool {
		return c.n == n && c.ctx.Err() == nil
	})
}

func (s *Kindling) showIssueStage(ctx context.Context, n int, stage string, waiting bool) {
	if waiting {
		stage = "Blocked"
	}
	if st, ok := boardStatus(stage); ok {
		s.showIssueStatus(ctx, n, st)
	}
}

// A running job cannot be reconciled for work, but its display can be repaired
// from its admitted stage and current slot claim. Read holds afresh.
func (s *Kindling) showRunningIssueStage(ctx context.Context, n int, stage string) {
	if !s.config().IssueStatus.Enabled() {
		return
	}
	issue, err := s.gh.Issue(ctx, n)
	if err != nil {
		s.log.Warn("observe running issue for status", "issue", n, "err", err)
		return
	}
	if issue.State != "open" || issue.HasLabel(labelActionNeeded) || !s.selects(issue) {
		return
	}
	pr, err := s.gh.PRForBranch(ctx, branchName(n))
	if err != nil {
		s.log.Warn("observe running pull request for status", "issue", n, "err", err)
		return
	}
	if held(issue, pr) {
		return
	}
	s.mu.Lock()
	waiting := s.hasSlotClaimLocked(n)
	s.mu.Unlock()
	s.showIssueStage(ctx, n, stage, waiting)
}
