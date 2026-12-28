package workitem

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

var errExternalBlocker = errors.New("dependency outside the target repository")

func (r reconciler) hasBlocker(issue github.Issue, blocker int) bool {
	repository := r.store.Identity().Repository
	return slices.ContainsFunc(issue.BlockedBy, func(ref github.IssueRef) bool {
		return ref.Number == blocker && strings.EqualFold(ref.Repository, repository)
	})
}

func (r reconciler) ensureBlockedBy(ctx context.Context, issue, cause int, name string) (bool, string, error) {
	readLink := func() (bool, error) {
		item, err := r.issues.RefreshIssue(ctx, issue)
		return r.hasBlocker(item, cause), err
	}
	// The live read finds a link whose write or checkpoint was lost.
	if linked, err := readLink(); err != nil || linked {
		return linked, "", err
	}
	cycle, err := r.dependencyClosesCycle(ctx, issue, cause)
	switch {
	case cycle:
		return false, "Linking " + name + " would create a dependency cycle.", nil
	case errors.Is(err, errExternalBlocker):
		return false, "Cannot check the dependency of " + name + " outside this repository.", nil
	case err != nil:
		return false, "", err
	}
	writeErr := r.repo.AddBlockedBy(ctx, issue, cause)
	refused := githubWriteRefused(writeErr)
	if writeErr != nil && !refused {
		// The next pass starts with a live read before it can add the link again.
		return false, "", writeErr
	}
	linked, err := readLink()
	if err != nil {
		return false, "", err
	}
	if linked {
		r.issues.InvalidateIssue(issue)
		return true, "", nil
	}
	if refused {
		return false, "GitHub refused the dependency on " + name + ".", nil
	}
	return false, "", nil
}

func (r reconciler) dependencyClosesCycle(ctx context.Context, issue, cause int) (bool, error) {
	return issues.ClosesCycle(issue, cause, func(number int) ([]int, error) {
		return r.dependencyBlockers(ctx, number)
	})
}

func (r reconciler) dependencyBlockers(ctx context.Context, number int) ([]int, error) {
	item, err := r.issues.RefreshIssue(ctx, number)
	if errors.Is(err, github.ErrNotFound) || err == nil && item.State == "CLOSED" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	repository := r.store.Identity().Repository
	var blockers []int
	for _, ref := range item.BlockedBy {
		if !strings.EqualFold(ref.Repository, repository) {
			return nil, errExternalBlocker
		}
		blockers = append(blockers, ref.Number)
	}
	return blockers, nil
}

// A definitive HTTP refusal needs an operator to resolve it. Rate limits,
// conflicts and uncertain responses can instead be retried by observation.
func githubWriteRefused(err error) bool {
	var status *github.StatusError
	if !errors.As(err, &status) {
		return false
	}
	switch status.Status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusGone, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}
