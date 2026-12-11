package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Activity is one entry of the repository activity feed.
type Activity struct {
	ID      int64
	Ref     string
	After   string
	Type    string
	ActorID int64 // Zero when GitHub names no actor, which no trust list accepts.
}

const (
	activityPageSize = 100
	activityMaxPages = 10
)

var nextLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// BranchActivity reads the repository activity of one branch, newest first, up
// to ten pages. The read is of GitHub's record at the time of the call: a
// response can omit entries, so a caller never infers that a move did not
// happen. Entries of other refs may appear, and the caller filters on Ref.
//
// Deliberate duplication: kindling/internal/github/github.go follows Link
// headers in list. This read goes through the App transport's token, timeout
// and rate-limit refusal and bounds its pages. Revisit sharing if a third
// paged REST read appears.
func (c *Client) BranchActivity(ctx context.Context, branch string) ([]Activity, error) {
	next := fmt.Sprintf("%s/repos/%s/%s/activity?ref=%s&per_page=%d", c.baseURL,
		url.PathEscape(c.owner), url.PathEscape(c.repo), url.QueryEscape("refs/heads/"+branch), activityPageSize)
	var all []Activity
	for page := 0; next != "" && page < activityMaxPages; page++ {
		entries, link, err := c.activityPage(ctx, next)
		if err != nil {
			return nil, err
		}
		all = append(all, entries...)
		next = ""
		if m := nextLink.FindStringSubmatch(link); m != nil {
			// The transport signs every request, so a next page elsewhere
			// than the API is refused rather than sent the installation token.
			if !strings.HasPrefix(m[1], c.baseURL+"/") {
				return nil, fmt.Errorf("GitHub activity next page is outside %s", c.baseURL)
			}
			next = m[1]
		}
	}
	return all, nil
}

func (c *Client) activityPage(ctx context.Context, target string) ([]Activity, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	response, err := c.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = response.Body.Close() }()
	if err := c.auth.responseError(response); err != nil {
		return nil, "", err
	}
	var raw []struct {
		ID           int64  `json:"id"`
		Ref          string `json:"ref"`
		After        string `json:"after"`
		ActivityType string `json:"activity_type"`
		Actor        *struct {
			ID int64 `json:"id"`
		} `json:"actor"`
	}
	if err := json.NewDecoder(response.Body).Decode(&raw); err != nil {
		return nil, "", fmt.Errorf("decode GitHub activity: %w", err)
	}
	entries := make([]Activity, len(raw))
	for i, entry := range raw {
		entries[i] = Activity{ID: entry.ID, Ref: entry.Ref, After: entry.After, Type: entry.ActivityType}
		if entry.Actor != nil {
			entries[i].ActorID = entry.Actor.ID
		}
	}
	return entries, response.Header.Get("Link"), nil
}
