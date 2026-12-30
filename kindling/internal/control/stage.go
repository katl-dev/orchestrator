package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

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
