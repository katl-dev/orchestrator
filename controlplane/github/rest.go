package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

func (c *Client) repoURL(path string) string {
	return c.baseURL + "/repos/" + c.auth.repositoryPath + path
}

func (c *Client) getJSON(ctx context.Context, target string, result any) error {
	_, err := c.restJSON(ctx, http.MethodGet, target, nil, result)
	return err
}

// restJSON sends one request through the authenticated, time-limited App client.
func (c *Client) restJSON(ctx context.Context, method, target string, body, result any) (string, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return "", err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if body != nil {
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

var nextLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// Deliberate duplication: readPages in kindling/internal/github/github.go also
// follows Link headers. Share the traversal when both clients use one transport.
func (c *Client) restPages(first string, maxPages int, read func(string) (string, error)) error {
	seen := make(map[string]bool)
	for next := first; next != "" && (maxPages == 0 || len(seen) < maxPages); {
		// The App transport signs requests, so follow only links on the API.
		if !strings.HasPrefix(next, c.baseURL+"/") || seen[next] {
			return fmt.Errorf("invalid GitHub pagination URL %q", next)
		}
		seen[next] = true
		link, err := read(next)
		if err != nil {
			return err
		}
		next = ""
		if match := nextLink.FindStringSubmatch(link); match != nil {
			next = match[1]
		}
	}
	return nil
}
