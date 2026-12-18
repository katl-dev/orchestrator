package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
