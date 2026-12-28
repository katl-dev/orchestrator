package github

import (
	"context"
	"net/http"
	"time"
)

// OpenMilestones lists every open milestone of the target repository.
func (c *Client) OpenMilestones(ctx context.Context) ([]Milestone, error) {
	var milestones []Milestone
	err := readRESTList(ctx, c, c.repoURL("/milestones?state=open&per_page=100"), func(m Milestone) bool {
		milestones = append(milestones, m)
		return true
	})
	return milestones, err
}

// CreateMilestone creates an open milestone. A retry lists open milestones by
// title before creating, and GitHub refuses a second milestone of the same title.
func (c *Client) CreateMilestone(ctx context.Context, title string, due time.Time) (Milestone, error) {
	var result Milestone
	request := struct {
		Title string `json:"title"`
		Due   string `json:"due_on"`
	}{Title: title, Due: due.UTC().Format(time.RFC3339)}
	_, err := c.restJSON(ctx, http.MethodPost, c.repoURL("/milestones"), request, &result)
	return result, err
}
