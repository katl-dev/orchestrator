package github

import (
	"context"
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
		next, err = c.nextRESTPage(link)
		if err != nil {
			return nil, err
		}
	}
	return all, nil
}

func (c *Client) activityPage(ctx context.Context, target string) ([]Activity, string, error) {
	var raw []struct {
		ID           int64  `json:"id"`
		Ref          string `json:"ref"`
		After        string `json:"after"`
		ActivityType string `json:"activity_type"`
		Actor        *struct {
			ID int64 `json:"id"`
		} `json:"actor"`
	}
	link, err := c.restJSON(ctx, http.MethodGet, target, nil, &raw)
	if err != nil {
		return nil, "", fmt.Errorf("read GitHub activity page: %w", err)
	}
	entries := make([]Activity, len(raw))
	for i, entry := range raw {
		entries[i] = Activity{ID: entry.ID, Ref: entry.Ref, After: entry.After, Type: entry.ActivityType}
		if entry.Actor != nil {
			entries[i].ActorID = entry.Actor.ID
		}
	}
	return entries, link, nil
}

func (c *Client) nextRESTPage(link string) (string, error) {
	match := nextLink.FindStringSubmatch(link)
	if match == nil {
		return "", nil
	}
	// The transport signs every request, so only follow links to the API.
	if !strings.HasPrefix(match[1], c.baseURL+"/") {
		return "", fmt.Errorf("GitHub next page is outside %s", c.baseURL)
	}
	return match[1], nil
}

// readRESTList visits a REST collection in order, following its Link headers.
func readRESTList[T any](ctx context.Context, c *Client, next string, visit func(T)) error {
	seen := make(map[string]bool)
	for next != "" {
		if seen[next] {
			return fmt.Errorf("GitHub REST pagination did not advance")
		}
		seen[next] = true
		var page []T
		link, err := c.restJSON(ctx, http.MethodGet, next, nil, &page)
		if err != nil {
			return err
		}
		for _, item := range page {
			visit(item)
		}
		next, err = c.nextRESTPage(link)
		if err != nil {
			return err
		}
	}
	return nil
}
