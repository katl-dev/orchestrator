// Package ownpaths checks whether a pull request needs maintainer approval
// and whether the current head has it.
package ownpaths

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/target"
)

type repository interface {
	CommitChange(context.Context, string) (github.Change, error)
	PRReviews(context.Context, int) (github.Reviews, error)
}

type trustSource interface {
	MaintainerPredicate(context.Context) (func(int64) bool, error)
}

// Checker reads own-path and approval facts afresh on each call.
type Checker struct {
	repo  repository
	trust trustSource
}

// New wires the repository reads and maintainer trust used by a Checker.
func New(repo repository, trust trustSource) Checker {
	return Checker{repo: repo, trust: trust}
}

// Result holds the approval facts for a head. An unreadable head change counts
// as touching own paths and can only be approved by a review of that head.
type Result struct {
	OwnPaths bool
	Approved bool
}

// Check reads the facts for the caller's PR head. A failure to read reviews
// or resolve trust leaves the observation unfinished so the caller retries.
//
// Deliberate duplication: the commit coverage check mirrors sameChange in
// kindling/internal/control/kindling.go. Joining it and reviewVerdicts is worth
// it when kindling compares account IDs and reads changes from GitHub.
func (c Checker) Check(ctx context.Context, number int, head string, cfg target.Config) (Result, error) {
	if len(cfg.Orchestrator.Paths) == 0 {
		return Result{}, nil
	}
	change, changeErr := c.repo.CommitChange(ctx, head)
	result := Result{OwnPaths: changeErr != nil}
	if changeErr != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		slog.Warn("read pull request head change", "pull_request", number, "head", head, "error", changeErr)
	} else {
		for path := range change.Paths() {
			if cfg.OwnPath(path) {
				result.OwnPaths = true
				break
			}
		}
		if !result.OwnPaths {
			return result, nil
		}
	}
	maintainer, err := c.trust.MaintainerPredicate(ctx)
	if err != nil {
		return Result{}, err
	}
	reviews, err := c.repo.PRReviews(ctx, number)
	if err != nil {
		return Result{}, fmt.Errorf("read reviews of pull request %d: %w", number, err)
	}
	approvals, requestedChanges := reviewVerdicts(reviews.Submitted, maintainer)
	if requestedChanges {
		return result, nil
	}
	if slices.Contains(approvals, head) {
		result.Approved = true
		return result, nil
	}
	if changeErr != nil {
		return result, nil
	}
	for _, commit := range approvals {
		other, err := c.repo.CommitChange(ctx, commit)
		if err != nil {
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			slog.Warn("read approved change", "pull_request", number, "commit", commit, "error", err)
			continue
		}
		if change.Equal(other) {
			result.Approved = true
			break
		}
	}
	return result, nil
}

// reviewVerdicts takes the latest decisive review per trusted account. A
// dismissal supersedes earlier verdicts, and a comment does not affect them.
//
// Deliberate duplication: kindling/internal/control/approval.go has the
// login-based reviewVerdicts. Joining it and Check's commit coverage is worth
// it when kindling compares account IDs and reads changes from GitHub.
func reviewVerdicts(reviews []github.Review, maintainer func(int64) bool) (approvals []string, requestedChanges bool) {
	latest := make(map[int64]github.Review)
	for _, r := range reviews {
		if !maintainer(r.AuthorID) {
			continue
		}
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
		default:
			continue
		}
		if prior, ok := latest[r.AuthorID]; ok && r.SubmittedAt.Before(prior.SubmittedAt) {
			continue
		}
		latest[r.AuthorID] = r
	}
	for _, id := range slices.Sorted(maps.Keys(latest)) {
		switch r := latest[id]; r.State {
		case "APPROVED":
			if r.CommitOID != "" {
				approvals = append(approvals, r.CommitOID)
			}
		case "CHANGES_REQUESTED":
			requestedChanges = true
		}
	}
	return approvals, requestedChanges
}
