package workitem

import (
	"context"

	"github.com/katl-dev/orchestrator/controlplane/dependency"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

func (r reconciler) hasBlocker(issue github.Issue, blocker int) bool {
	return dependency.Has(r.store.Identity().Repository, issue, blocker)
}

func (r reconciler) ensureBlockedBy(ctx context.Context, issue, cause int, name string) (bool, string, error) {
	return dependency.Ensure(ctx, r.store.Identity().Repository, r.repo, r.issues, issue, cause, name)
}

func (r reconciler) dependencyClosesCycle(ctx context.Context, issue, cause int) (bool, error) {
	return dependency.ClosesCycle(ctx, r.store.Identity().Repository, r.issues, issue, cause)
}

func (r reconciler) dependencyBlockers(ctx context.Context, number int) ([]int, error) {
	return dependency.Blockers(ctx, r.store.Identity().Repository, r.issues, number)
}
