package observe

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Records reads the issues that kindling's records name.
type Records struct {
	GitHub *github.Client
}

// RecordedIssue is issue n as a record names it. A missing recorded issue is
// neither open nor completed. It neither blocks the source nor earns split
// credit.
func (r Records) RecordedIssue(ctx context.Context, n int) (github.Issue, error) {
	ghIssue, err := r.GitHub.Issue(ctx, n)
	if github.IsNotFound(err) {
		return github.Issue{}, nil
	}
	return ghIssue, err
}
