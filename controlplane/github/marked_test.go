package github

import (
	"context"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/issues"
)

type markedCommentSource struct {
	comments []Comment
}

func (markedCommentSource) AppAccountID(context.Context) (int64, error) { return 42, nil }

func (s markedCommentSource) IssueComments(context.Context, int) ([]Comment, error) {
	return s.comments, nil
}

// A marker belongs to a keyed write only when it is the App's footer.
func TestMarkedComments(t *testing.T) {
	app := Actor{ID: 42}
	prefix := issues.ToolPrefix
	src := markedCommentSource{comments: []Comment{
		{ID: 6, Author: app, Body: issues.Marker(prefix, "plan", "second")},
		{ID: 1, Author: Actor{ID: 7}, Body: issues.Marker(prefix, "plan", "forged")},
		{ID: 2, Author: app, Body: issues.Marker(prefix, "plan", "quoted") + "\n\nMore text"},
		{ID: 4, Author: app, Body: issues.Marker(prefix, "draft", "first")},
		{ID: 3, Author: app, Body: issues.Marker(prefix, "review", "other")},
	}}
	got, err := MarkedComments(t.Context(), src, 7, prefix, "plan", "draft")
	want := []Keyed{{ID: 4, Kind: "draft", Key: "first"}, {ID: 6, Kind: "plan", Key: "second"}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("MarkedComments = %v, %v, want %v", got, err, want)
	}
}
