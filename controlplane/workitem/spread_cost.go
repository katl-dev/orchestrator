package workitem

import (
	"context"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review/spread"
)

type mergeHistorySource interface {
	MergeHistory(context.Context, string, []string) ([]github.PR, error)
}

// ObserveChangeCosts joins a first-parent window to the repository's merged
// PR history. Direct commits and PRs without an attributable work branch or
// recorded attempts retain unknown cost coverage.
func ObserveChangeCosts(ctx context.Context, store *controlplane.Store, repo mergeHistorySource, branch string, changes []spread.Change) error {
	commits := make([]string, 0, len(changes))
	for _, change := range changes {
		commits = append(commits, change.Commit)
	}
	history, err := repo.MergeHistory(ctx, branch, commits)
	if err != nil {
		return err
	}
	byCommit := map[string]int{}
	var merges []measures.MergedPR
	for _, pr := range history {
		if !pr.Merged || pr.MergedAt.IsZero() {
			continue
		}
		if pr.BaseRef == branch && pr.MergeOID != "" {
			if n, ok := byCommit[pr.MergeOID]; ok && n != pr.Number {
				// More than one PR claims this first-parent step.
				byCommit[pr.MergeOID] = 0
			} else {
				byCommit[pr.MergeOID] = pr.Number
			}
		}
		if issue, ok := BranchIssue(pr.HeadRef); ok && !pr.IsCrossRepository {
			merges = append(merges, measures.MergedPR{Number: pr.Number, Issue: issue, Merged: pr.MergedAt})
		}
	}
	var selected []int
	for _, change := range changes {
		if pr := byCommit[change.Commit]; pr != 0 {
			selected = append(selected, pr)
		}
	}
	costs, err := store.MergeCosts(ctx, merges, selected)
	if err != nil {
		return err
	}
	for i := range changes {
		change := &changes[i]
		change.PR = byCommit[change.Commit]
		change.Cost = costs[change.PR]
	}
	return nil
}
