package decisions

import (
	"context"
	"errors"

	"github.com/katl-dev/orchestrator/controlplane/github"
)

type AppGitHub struct {
	*github.Client
	branch func(int) string
}

func NewAppGitHub(client *github.Client, branch func(int) string) *AppGitHub {
	return &AppGitHub{Client: client, branch: branch}
}

func (g *AppGitHub) Comments(ctx context.Context, number int) ([]Comment, error) {
	app, err := g.AppAccountID(ctx)
	if err != nil {
		return nil, err
	}
	comments, err := g.IssueComments(ctx, number)
	if errors.Is(err, github.ErrNotFound) {
		comments, err = g.PRComments(ctx, number)
	}
	if err != nil {
		return nil, err
	}
	var own []Comment
	for _, c := range comments {
		if c.Author.ID == app {
			own = append(own, Comment{ID: c.ID, Body: c.Body, URL: c.URL})
		}
	}
	return own, nil
}

func (g *AppGitHub) DeleteComment(ctx context.Context, _ int, id int64) error {
	return g.Client.DeleteComment(ctx, id)
}

func (g *AppGitHub) OpenPullRequest(ctx context.Context, issue int) (int, error) {
	prs, err := g.BranchPullRequests(ctx, g.branch(issue))
	if err != nil {
		return 0, err
	}
	var number int
	for _, pr := range prs {
		if pr.State == "OPEN" {
			number = max(number, pr.Number)
		}
	}
	return number, nil
}
