package github

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

// CloseIssue sets the issue's state to closed as completed. The caller reads
// the current state before writing and reads it again if the response is lost.
//
// Deliberate duplication: CloseIssue in kindling/internal/github/github.go
// sets the same state and reason through Kindling's GitHub client. Share the
// write when the clients use a common request path for issue updates.
func (c *Client) CloseIssue(ctx context.Context, n int) error {
	target := fmt.Sprintf("%s/repos/%s/issues/%d", c.baseURL, c.auth.repositoryPath, n)
	body := strings.NewReader(`{"state":"closed","state_reason":"completed"}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, target, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	return c.auth.responseError(response)
}
