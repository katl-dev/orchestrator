package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Activity is one entry of the repository activity feed.
type Activity struct {
	ID        int64
	Ref       string
	After     string
	Type      string
	ActorID   int64 // Zero when GitHub names no actor, which no trust list accepts.
	Timestamp time.Time
}

const (
	activityPageSize = 100
	activityMaxPages = 10
)

// BranchActivity reads the repository activity of one branch, newest first, up
// to ten pages. The read is of GitHub's record at the time of the call: a
// response can omit entries, so a caller never infers that a move did not
// happen. Entries of other refs may appear, and the caller filters on Ref.
func (c *Client) BranchActivity(ctx context.Context, branch string) ([]Activity, error) {
	first := c.repoURL(fmt.Sprintf("/activity?ref=%s&per_page=%d",
		url.QueryEscape("refs/heads/"+branch), activityPageSize))
	var all []Activity
	err := c.restPages(first, activityMaxPages, func(next string) (string, error) {
		var raw []struct {
			ID           int64     `json:"id"`
			Ref          string    `json:"ref"`
			After        string    `json:"after"`
			ActivityType string    `json:"activity_type"`
			Timestamp    time.Time `json:"timestamp"`
			Actor        *struct {
				ID int64 `json:"id"`
			} `json:"actor"`
		}
		link, err := c.restJSON(ctx, http.MethodGet, next, nil, &raw)
		for _, entry := range raw {
			a := Activity{ID: entry.ID, Ref: entry.Ref, After: entry.After, Type: entry.ActivityType, Timestamp: entry.Timestamp}
			if entry.Actor != nil {
				a.ActorID = entry.Actor.ID
			}
			all = append(all, a)
		}
		return link, err
	})
	if err != nil {
		return nil, err
	}
	return all, nil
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

// readRESTList visits a REST collection in order until visit returns false.
func readRESTList[T any](ctx context.Context, c *Client, next string, visit func(T) bool) error {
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
			if !visit(item) {
				return nil
			}
		}
		next, err = c.nextRESTPage(link)
		if err != nil {
			return err
		}
	}
	return nil
}
