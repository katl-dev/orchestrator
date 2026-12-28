// Package holdtest supplies an in-memory GitHub for spend hold tests.
package holdtest

import (
	"context"
	"slices"

	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

type GitHub struct {
	Posted      map[int][]decisions.Comment
	IssueLabels map[int][]string
	LabelAdds   int
	LastID      int64
}

func NewGitHub() *GitHub {
	return &GitHub{Posted: make(map[int][]decisions.Comment), IssueLabels: make(map[int][]string)}
}

func (g *GitHub) Comments(_ context.Context, number int) ([]decisions.Comment, error) {
	return g.Posted[number], nil
}

func (g *GitHub) CreateComment(_ context.Context, number int, body string) (int64, error) {
	g.LastID++
	g.Posted[number] = append(g.Posted[number], decisions.Comment{ID: g.LastID, Body: body})
	return g.LastID, nil
}

func (g *GitHub) DeleteComment(_ context.Context, number int, id int64) error {
	g.Posted[number] = slices.DeleteFunc(g.Posted[number], func(c decisions.Comment) bool { return c.ID == id })
	return nil
}

func (g *GitHub) Labels(_ context.Context, number int) ([]string, error) {
	return g.IssueLabels[number], nil
}

func (*GitHub) IssueTimeline(context.Context, int) ([]github.IssueEvent, error) {
	return nil, nil
}

func (g *GitHub) EnsureLabel(_ context.Context, number int, label string) error {
	if slices.ContainsFunc(g.IssueLabels[number], func(current string) bool { return issues.SameLabel(current, label) }) {
		return nil
	}
	g.LabelAdds++
	g.IssueLabels[number] = append(g.IssueLabels[number], label)
	return nil
}

func (g *GitHub) OpenPullRequest(context.Context, int) (int, error) { return 0, nil }
