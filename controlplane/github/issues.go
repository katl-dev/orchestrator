package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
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
	next := c.issuesURL() + "?" + query.Encode()
	var result []Issue
	seen := make(map[string]bool)
	for next != "" {
		if seen[next] {
			return nil, fmt.Errorf("GitHub issues pagination did not advance")
		}
		seen[next] = true
		var page []struct {
			Number      int
			Body, State string
			User        struct{ ID int64 }
			PullRequest json.RawMessage `json:"pull_request"`
		}
		link, err := c.restJSON(ctx, http.MethodGet, next, nil, &page)
		if err != nil {
			return nil, err
		}
		for _, item := range page {
			if item.PullRequest == nil && item.User.ID == id {
				result = append(result, Issue{
					Number: item.Number, Body: item.Body, State: strings.ToUpper(item.State),
					Author: Actor{ID: id, Bot: true},
				})
			}
		}
		next, err = c.nextRESTPage(link)
		if err != nil {
			return nil, err
		}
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
	return c.baseURL + "/repos/" + c.auth.repositoryPath + "/issues"
}

func (c *Client) issueURL(n int) string {
	return fmt.Sprintf("%s/%d", c.issuesURL(), n)
}

func (c *Client) getJSON(ctx context.Context, target string, result any) error {
	_, err := c.restJSON(ctx, http.MethodGet, target, nil, result)
	return err
}

func (c *Client) restJSON(ctx context.Context, method, target string, payload, result any) (string, error) {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return "", err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	if err := c.auth.responseError(response); err != nil {
		return "", err
	}
	if result != nil {
		if err := json.NewDecoder(response.Body).Decode(result); err != nil {
			return "", err
		}
	}
	return response.Header.Get("Link"), nil
}
