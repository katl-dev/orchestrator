package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// CreatePullRequest opens a pull request. After an uncertain response, the
// caller looks for the App's marker on the branch before repeating the create.
func (c *Client) CreatePullRequest(ctx context.Context, base, head, title, body string) (int64, error) {
	var result struct{ Number int64 }
	_, err := c.restJSON(ctx, http.MethodPost, c.repoURL("/pulls"), map[string]string{
		"base": base, "head": head, "title": title, "body": body,
	}, &result)
	if err == nil && result.Number <= 0 {
		err = errors.New("GitHub returned no pull request number")
	}
	return result.Number, err
}

// EditPullRequest sets the title and body. The caller reads both from GitHub
// and skips the edit when they already match, including after a lost response.
//
// Deliberate duplication: EditPR in kindling/internal/github/github.go also sets both fields.
// Share the operation when both clients use the same REST transport or a third client needs it.
func (c *Client) EditPullRequest(ctx context.Context, n int, title, body string) error {
	_, err := c.restJSON(ctx, http.MethodPatch, c.repoURL(fmt.Sprintf("/pulls/%d", n)),
		map[string]string{"title": title, "body": body}, nil)
	return err
}

// ClosePullRequest closes the PR without merging. A fresh read of its state
// before writing and after a lost response detects repeats.
func (c *Client) ClosePullRequest(ctx context.Context, n int) error {
	_, err := c.restJSON(ctx, http.MethodPatch, c.repoURL(fmt.Sprintf("/pulls/%d", n)),
		map[string]string{"state": "closed"}, nil)
	return err
}

// OpenPullRequestsBasedOn includes PRs from forks that use the local branch
// as their base. The branch's head PR lookup cannot see these dependants.
func (c *Client) OpenPullRequestsBasedOn(ctx context.Context, branch string) ([]int, error) {
	query := url.Values{"state": {"open"}, "base": {branch}, "per_page": {"100"}}
	var numbers []int
	err := readRESTList(ctx, c, c.repoURL("/pulls")+"?"+query.Encode(), func(pr struct{ Number int }) bool {
		numbers = append(numbers, pr.Number)
		return true
	})
	return numbers, err
}

// DefaultBranch reads the repository's current default branch name.
func (c *Client) DefaultBranch(ctx context.Context) (string, error) {
	var result struct {
		Name string `json:"default_branch"`
	}
	if err := c.getJSON(ctx, c.repoURL(""), &result); err != nil {
		return "", err
	}
	if result.Name == "" {
		return "", errors.New("GitHub returned no default branch")
	}
	return result.Name, nil
}

// MergeHistory finds PRs for the requested first-parent commits and the merge
// history of their repository-local head branches. Only merge facts are
// populated in these snapshots. Merges to other bases can
// bound charges to a reused branch. Creation order is stable across PR edits
// but does not bound merge time, so read every page.
func (c *Client) MergeHistory(ctx context.Context, base string, commits []string) ([]PR, error) {
	if len(commits) == 0 {
		return nil, nil
	}
	wanted := map[string]bool{}
	for _, commit := range commits {
		wanted[commit] = true
	}
	branches := map[string]bool{}
	var prs []PR
	_, err := scan(ctx, true, time.Time{}, func(after *string) (connection[graphPR], error) {
		data, err := graphQuery[struct{ PullRequests connection[graphPR] }](ctx, c, mergedPRsQuery,
			map[string]any{"after": after})
		return data.PullRequests, err
	}, func(node graphPR) time.Time { return node.MergedAt }, func(node graphPR) error {
		if node.Number <= 0 || !node.Merged || node.MergedAt.IsZero() {
			return fmt.Errorf("GitHub returned an incomplete merged PR: %d", node.Number)
		}
		prs = append(prs, node.snapshot())
		if node.BaseRefName == base && wanted[node.MergeCommit.OID] && !node.IsCrossRepository {
			branches[node.HeadRefName] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(prs, func(pr PR) bool {
		return (pr.BaseRef != base || !wanted[pr.MergeOID]) &&
			(pr.IsCrossRepository || !branches[pr.HeadRef])
	}), nil
}

// ChangedPRs reads pull requests of every state updated strictly after since.
func (c *Client) ChangedPRs(ctx context.Context, since time.Time) ([]PR, time.Time, error) {
	var result []PR
	high, err := c.scanPRs(ctx, since.IsZero(), since, []string{"OPEN", "CLOSED", "MERGED"}, func(pr PR) {
		result = append(result, pr)
	})
	if err != nil {
		return nil, since, err
	}
	return result, high, nil
}

func (c *Client) scanPRs(ctx context.Context, full bool, water time.Time, states []string, visit func(PR)) (time.Time, error) {
	return scan(ctx, full, water, func(after *string) (connection[graphPR], error) {
		data, err := graphQuery[struct{ PullRequests connection[graphPR] }](ctx, c, prsQuery,
			map[string]any{"after": after, "states": states})
		return data.PullRequests, err
	}, func(node graphPR) time.Time { return node.UpdatedAt }, func(node graphPR) error {
		visit(node.snapshot())
		return nil
	})
}

// ClosingPullRequests reads this repository's pull requests in all states that
// GitHub links as closing the issue.
//
// Deliberate duplication: ClosingPullRequests in
// kindling/internal/github/linked.go reads the same connection.
// Share the lookup when both clients can use the same transport and PR type.
func (c *Client) ClosingPullRequests(ctx context.Context, number int) ([]PR, error) {
	type closingPR struct {
		graphPR
		Repository struct{ NameWithOwner string }
	}
	var prs []PR
	var after *string
	cursors := make(map[string]bool)
	for {
		data, err := graphQuery[struct {
			Issue *struct {
				ClosedByPullRequestsReferences *connection[closingPR]
			}
		}](ctx, c, closingPRsQuery, map[string]any{"number": number, "after": after})
		if err != nil {
			return nil, err
		}
		if data.Issue == nil {
			return nil, ErrNotFound
		}
		page := data.Issue.ClosedByPullRequestsReferences
		if page == nil {
			return nil, fmt.Errorf("GitHub issue #%d has unreadable closing pull requests", number)
		}
		for _, node := range page.Nodes {
			if strings.EqualFold(node.Repository.NameWithOwner, c.owner+"/"+c.repo) {
				prs = append(prs, node.snapshot())
			}
		}
		after, err = nextPage(page.PageInfo, cursors)
		if err != nil || after == nil {
			return prs, err
		}
	}
}
