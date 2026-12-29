// Package dependency checks and reconciles local issue dependency links.
package dependency

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

// ErrExternalBlocker means the dependency graph leaves the target repository.
var ErrExternalBlocker = errors.New("dependency outside the target repository")

// Has reports whether the issue already waits for the blocker in this repository.
func Has(repository string, issue github.Issue, blocker int) bool {
	return slices.ContainsFunc(issue.BlockedBy, func(ref github.IssueRef) bool {
		return ref.Number == blocker && strings.EqualFold(ref.Repository, repository)
	})
}

type repositoryWriter interface {
	AddBlockedBy(context.Context, int, int) error
}

type issueReader interface {
	RefreshIssue(context.Context, int) (github.Issue, error)
	InvalidateIssue(int)
}

// Ensure reconciles a dependency. A reason means the link cannot be made.
func Ensure(ctx context.Context, repository string, repo repositoryWriter, source issueReader, issue, cause int, name string) (bool, string, error) {
	readLink := func() (bool, error) {
		item, err := source.RefreshIssue(ctx, issue)
		return Has(repository, item, cause), err
	}
	// The live read finds a link whose write or checkpoint was lost.
	if linked, err := readLink(); err != nil || linked {
		return linked, "", err
	}
	cycle, err := ClosesCycle(ctx, repository, source, issue, cause)
	switch {
	case cycle:
		return false, "Linking " + name + " would create a dependency cycle.", nil
	case errors.Is(err, ErrExternalBlocker):
		return false, "Cannot check the dependency of " + name + " outside this repository.", nil
	case err != nil:
		return false, "", err
	}
	writeErr := repo.AddBlockedBy(ctx, issue, cause)
	refused := github.WriteRefused(writeErr)
	if writeErr != nil && !refused {
		// The next pass starts with a live read before it can add the link again.
		return false, "", writeErr
	}
	linked, err := readLink()
	if err != nil {
		return false, "", err
	}
	if linked {
		source.InvalidateIssue(issue)
		return true, "", nil
	}
	if refused {
		return false, "GitHub refused the dependency on " + name + ".", nil
	}
	return false, "", nil
}

// ClosesCycle reports whether the proposed link closes a cycle.
func ClosesCycle(ctx context.Context, repository string, source issueReader, issue, cause int) (bool, error) {
	return issues.ClosesCycle(issue, cause, func(number int) ([]int, error) {
		return Blockers(ctx, repository, source, number)
	})
}

// Blockers reads the local dependencies of an open issue.
func Blockers(ctx context.Context, repository string, source issueReader, number int) ([]int, error) {
	item, err := source.RefreshIssue(ctx, number)
	if errors.Is(err, github.ErrNotFound) || err == nil && item.State == "CLOSED" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var blockers []int
	for _, ref := range item.BlockedBy {
		if !strings.EqualFold(ref.Repository, repository) {
			return nil, ErrExternalBlocker
		}
		blockers = append(blockers, ref.Number)
	}
	return blockers, nil
}
