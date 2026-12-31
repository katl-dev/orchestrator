package workitem

import (
	"context"

	"github.com/katl-dev/orchestrator/controlplane/dependency"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

func (r reconciler) dependencies() dependency.Graph {
	return dependency.Graph{
		Repository: r.store.Identity().Repository,
		Read:       r.issues.RefreshIssue,
		Add:        r.repo.AddBlockedBy,
	}
}

func (r reconciler) hasBlocker(issue github.Issue, blocker int) bool {
	return r.dependencies().HasBlocker(issue, blocker)
}

func (r reconciler) ensureBlockedBy(ctx context.Context, issue, cause int) (bool, string, error) {
	link := dependency.Link{Waiting: issue, Blocker: cause}
	linked, why, err := r.dependencies().Ensure(ctx, &link, nil, nil)
	if linked {
		r.issues.InvalidateIssue(issue)
	}
	return linked, why, err
}
