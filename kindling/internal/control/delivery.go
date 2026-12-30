package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// openPRsByIssue indexes the open delivery pull requests by issue.
func (s *Kindling) openPRsByIssue(ctx context.Context) (map[int]*github.PR, error) {
	prs, err := s.gh.OpenPRs(ctx)
	if err != nil {
		return nil, err
	}
	return openPRByIssue(prs, s.gh.Repo), nil
}

func openPRByIssue(prs []github.PR, repo string) map[int]*github.PR {
	byIssue := map[int]*github.PR{}
	for _, pr := range prs {
		if n, ok := issue.PRIssue(pr, repo); ok {
			p := pr
			byIssue[n] = &p
		}
	}
	return byIssue
}
