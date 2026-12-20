package github

import (
	"context"
	"fmt"
)

type PlanningStatus struct {
	ID, Name string
	Category struct{ State string }
}

func (c *Client) PlanningStatuses(ctx context.Context) ([]PlanningStatus, error) {
	const query = `query($owner: String!, $name: String!, $after: String) {
  repository(owner: $owner, name: $name) {
    planningStatuses(first: 100, after: $after) {
      nodes { id name category { state } }
      pageInfo { hasNextPage endCursor }
    }
  }
}`
	var statuses []PlanningStatus
	vars := map[string]any{"after": nil}
	for {
		var resp struct {
			Repository struct {
				PlanningStatuses *struct {
					Nodes    []PlanningStatus
					PageInfo gqlPage
				}
			}
		}
		if err := c.query(ctx, query, vars, &resp); err != nil {
			return nil, err
		}
		page := resp.Repository.PlanningStatuses
		if page == nil {
			return nil, fmt.Errorf("planning statuses are unavailable for %s", c.Repo)
		}
		statuses = append(statuses, page.Nodes...)
		if !page.PageInfo.HasNextPage {
			return statuses, nil
		}
		vars["after"] = page.PageInfo.EndCursor
	}
}

type issueStatus struct {
	ID, State string
	Status    struct{ ID string }
}

func (c *Client) issueStatus(ctx context.Context, n int) (issueStatus, error) {
	const query = `query($owner: String!, $name: String!, $n: Int!) {
  repository(owner: $owner, name: $name) {
    issue(number: $n) { id state status { id } }
  }
}`
	var resp struct {
		Repository struct{ Issue issueStatus }
	}
	if err := c.query(ctx, query, map[string]any{"n": n}, &resp); err != nil {
		return issueStatus{}, err
	}
	if resp.Repository.Issue.ID == "" {
		return issueStatus{}, fmt.Errorf("issue #%d has no accessible node ID", n)
	}
	return resp.Repository.Issue, nil
}

// SetIssueStatus sets a validated open status. Reading before writing settles
// lost responses and avoids redundant mutations. Serialize with closeIssue
// so a display update from resync cannot reopen an issue Kindling just closed.
func (c *Client) SetIssueStatus(ctx context.Context, n int, statusID string) error {
	c.issueStatusMu.Lock()
	defer c.issueStatusMu.Unlock()
	issue, err := c.issueStatus(ctx, n)
	if err != nil {
		return err
	}
	if issue.State != "OPEN" || issue.Status.ID == statusID {
		return nil
	}
	const mutation = `mutation($issue: ID!, $status: ID!) {
  setIssueStatus(input: {issueId: $issue, statusId: $status}) { clientMutationId }
}`
	return c.query(ctx, mutation, map[string]any{"issue": issue.ID, "status": statusID}, nil)
}
