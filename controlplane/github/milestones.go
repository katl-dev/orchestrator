package github

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// RenameMilestone changes only the title. The caller reads the milestone by
// number and compares its title before repeating a write.
func (c *Client) RenameMilestone(ctx context.Context, number int, title string) error {
	return c.patchMilestone(ctx, number, map[string]string{"title": title})
}

// SetMilestoneDue sets a milestone's due date. The caller reads the current
// date again before repeating a write whose response was lost.
func (c *Client) SetMilestoneDue(ctx context.Context, number int, due time.Time) error {
	return c.patchMilestone(ctx, number, map[string]string{"due_on": due.UTC().Format(time.RFC3339)})
}

func (c *Client) patchMilestone(ctx context.Context, number int, fields map[string]string) error {
	path := fmt.Sprintf("/milestones/%d", number)
	_, err := c.restJSON(ctx, http.MethodPatch, c.repoURL(path), fields, nil)
	return err
}

// OpenMilestones lists every open milestone of the target repository.
func (c *Client) OpenMilestones(ctx context.Context) ([]Milestone, error) {
	return c.milestones(ctx, "open")
}

// OpenMilestone looks up an open milestone by its exact title. A zero number
// means the list contained no match.
func (c *Client) OpenMilestone(ctx context.Context, title string) (Milestone, error) {
	open, err := c.OpenMilestones(ctx)
	if err != nil {
		return Milestone{}, err
	}
	for _, milestone := range open {
		if milestone.Title == title {
			return milestone, nil
		}
	}
	return Milestone{}, nil
}

// AllMilestones lists the target repository's open and closed milestones.
func (c *Client) AllMilestones(ctx context.Context) ([]Milestone, error) {
	return c.milestones(ctx, "all")
}

func (c *Client) milestones(ctx context.Context, state string) ([]Milestone, error) {
	var milestones []Milestone
	err := readRESTList(ctx, c, c.repoURL("/milestones?state="+state+"&per_page=100"), func(m Milestone) bool {
		milestones = append(milestones, m)
		return true
	})
	return milestones, err
}

// CreateMilestone creates an open milestone. A retry lists open milestones by
// title before creating, and GitHub refuses a second milestone of the same title.
func (c *Client) CreateMilestone(ctx context.Context, title string, due time.Time) (Milestone, error) {
	var result struct {
		Number int
		Title  string
	}
	request := struct {
		Title string `json:"title"`
		Due   string `json:"due_on"`
	}{Title: title, Due: due.UTC().Format(time.RFC3339)}
	_, err := c.restJSON(ctx, http.MethodPost, c.repoURL("/milestones"), request, &result)
	return Milestone{Number: result.Number, Title: result.Title}, err
}
