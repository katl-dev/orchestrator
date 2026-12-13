package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/issues"
)

// CreateIssue opens an issue and returns its repository issue number.
func (c *Client) CreateIssue(ctx context.Context, title, body string) (int64, error) {
	var result struct{ Number int64 }
	_, err := c.restJSON(ctx, http.MethodPost, c.issuesURL(), map[string]string{"title": title, "body": body}, &result)
	return result.Number, err
}

// AppIssuesSince lists the App's issues, including closed ones, updated since
// the given time. The returned snapshots carry the fields used in keyed lookup.
func (c *Client) AppIssuesSince(ctx context.Context, since time.Time) ([]Issue, error) {
	id, slug, err := c.appAccount(ctx)
	if err != nil {
		return nil, err
	}
	query := url.Values{
		"state":    {"all"},
		"since":    {since.UTC().Format(time.RFC3339)},
		"creator":  {slug + "[bot]"},
		"per_page": {"100"},
	}
	type issueRow struct {
		Number      int
		Body, State string
		User        struct{ ID int64 }
		PullRequest json.RawMessage `json:"pull_request"`
	}
	var result []Issue
	err = readRESTList(ctx, c, c.issuesURL()+"?"+query.Encode(), func(item issueRow) {
		if item.PullRequest == nil && item.User.ID == id {
			result = append(result, Issue{
				Number: item.Number, Body: item.Body, State: strings.ToUpper(item.State),
				Author: Actor{ID: id, Bot: true},
			})
		}
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// CloseIssue sets the issue's state to closed as completed. The caller reads
// the current state before writing and reads it again if the response is lost.
//
// Deliberate duplication: CloseIssue in kindling/internal/github/github.go
// sets the same state and reason through Kindling's GitHub client. Share the
// write when the clients use a common request path for issue updates.
func (c *Client) CloseIssue(ctx context.Context, n int) error {
	return c.patchIssue(ctx, n, issueState{State: "closed", Reason: "completed"})
}

// CloseIssueAsDuplicate closes n as a duplicate of issue number of.
func (c *Client) CloseIssueAsDuplicate(ctx context.Context, n, of int) error {
	var canonical struct{ ID int64 }
	if err := c.getJSON(ctx, c.issueURL(of), &canonical); err != nil {
		return fmt.Errorf("read canonical issue #%d: %w", of, err)
	}
	if canonical.ID <= 0 {
		return fmt.Errorf("canonical issue #%d has no usable database ID", of)
	}
	return c.patchIssue(ctx, n, issueState{State: "closed", Reason: "duplicate", DuplicateID: canonical.ID})
}

// ReopenIssue sets the issue's state to open.
func (c *Client) ReopenIssue(ctx context.Context, n int) error {
	return c.patchIssue(ctx, n, issueState{State: "open"})
}

// Labels reads live label membership for an issue or pull request.
func (c *Client) Labels(ctx context.Context, n int) ([]string, error) {
	var labels []string
	err := c.restPages(c.repoURL(fmt.Sprintf("/issues/%d/labels?per_page=100", n)), 0, func(next string) (string, error) {
		var page []struct{ Name string }
		link, err := c.restJSON(ctx, http.MethodGet, next, nil, &page)
		for _, label := range page {
			labels = append(labels, label.Name)
		}
		return link, err
	})
	return labels, err
}

// EnsureLabel adds a label if absent. The live label read detects a repeat,
// including when the response to a successful write was lost.
func (c *Client) EnsureLabel(ctx context.Context, n int, label string) error {
	labels, err := c.Labels(ctx, n)
	if err != nil {
		return err
	}
	for _, current := range labels {
		if issues.SameLabel(current, label) {
			return nil
		}
	}
	return c.AddLabel(ctx, n, label)
}

// AddLabel sets a label. Repeating the write preserves set membership.
//
// Deliberate duplication: AddLabel in kindling/internal/github/github.go also
// sets a label. Share the write when the clients use a common REST transport.
func (c *Client) AddLabel(ctx context.Context, n int, label string) error {
	_, err := c.restJSON(ctx, http.MethodPost, c.repoURL(fmt.Sprintf("/issues/%d/labels", n)),
		map[string][]string{"labels": {label}}, nil)
	return err
}

// DeleteComment addresses one comment. The keyed caller skips absent comments
// on retry and also accepts a 404 if a prior delete landed.
func (c *Client) DeleteComment(ctx context.Context, id int64) error {
	_, err := c.restJSON(ctx, http.MethodDelete, c.repoURL(fmt.Sprintf("/issues/comments/%d", id)), nil, nil)
	return err
}

type issueState struct {
	State       string `json:"state"`
	Reason      string `json:"state_reason,omitempty"`
	DuplicateID int64  `json:"duplicate_issue_id,omitempty"`
}

func (c *Client) patchIssue(ctx context.Context, n int, state issueState) error {
	_, err := c.restJSON(ctx, http.MethodPatch, c.issueURL(n), state, nil)
	return err
}

func (c *Client) issuesURL() string {
	return c.repoURL("/issues")
}

func (c *Client) issueURL(n int) string {
	return fmt.Sprintf("%s/%d", c.issuesURL(), n)
}
