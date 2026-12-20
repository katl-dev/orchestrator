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

func TestKeyedAppComments(t *testing.T) {
	app := Actor{ID: 42}
	prefix := issues.ToolPrefix
	draft := issues.Marker(prefix, "draft", "draft-key")
	plan := issues.Marker(prefix, "plan", "plan-key")
	for _, tt := range []struct {
		name     string
		app      int64
		comments []Comment
		want     []Keyed
	}{
		{
			name: "reject other authors",
			app:  app.ID,
			comments: []Comment{
				{ID: 2, Author: app, Body: draft},
				{ID: 1, Author: Actor{ID: 7}, Body: draft},
			},
			want: []Keyed{{ID: 2, Kind: "draft", Key: "draft-key"}},
		},
		{
			name:     "reject zero author for unknown App",
			comments: []Comment{{ID: 1, Body: draft}},
		},
		{
			name: "match requested kinds and prefix in ascending ID order",
			app:  app.ID,
			comments: []Comment{
				{ID: 5, Author: app, Body: draft},
				{ID: 4, Author: app, Body: "No marker"},
				{ID: 3, Author: app, Body: issues.Marker("other", "draft", "other-key")},
				{ID: 2, Author: app, Body: plan},
				{ID: 1, Author: app, Body: draft},
			},
			want: []Keyed{
				{ID: 1, Kind: "draft", Key: "draft-key"},
				{ID: 2, Kind: "plan", Key: "plan-key"},
				{ID: 5, Kind: "draft", Key: "draft-key"},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := KeyedComments(AppComments(tt.comments, tt.app), prefix, "plan", "draft")
			if !slices.Equal(got, tt.want) {
				t.Fatalf("keyed App comments = %v, want %v", got, tt.want)
			}
		})
	}
}

type markedPullRequestSource struct {
	prs []PR
}

func (markedPullRequestSource) AppAccountID(context.Context) (int64, error) { return 42, nil }

func (s markedPullRequestSource) BranchPullRequests(context.Context, string) ([]PR, error) {
	return s.prs, nil
}

func TestMarkedPullRequestKey(t *testing.T) {
	const kind = "pull-request"
	const appID = 42
	const key = "7/attempt"
	marker := issues.Marker(issues.ToolPrefix, kind, key)
	app := Actor{ID: appID}
	for _, tt := range []struct {
		name string
		pr   PR
		app  int64
		want string
	}{
		{"closed", PR{Author: app, State: "CLOSED", Body: marker}, appID, key},
		{"merged", PR{Author: app, State: "MERGED", Merged: true, Body: marker}, appID, key},
		{"other author", PR{Author: Actor{ID: 7}, State: "OPEN", Body: marker}, appID, ""},
		{"unknown App", PR{State: "OPEN", Body: marker}, 0, ""},
		{"wrong kind", PR{Author: app, State: "OPEN", Body: issues.Marker(issues.ToolPrefix, "plan", key)}, appID, ""},
		{"no footer", PR{Author: app, State: "OPEN", Body: marker + "\n\nMore text"}, appID, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := MarkedPullRequestKey(tt.pr, tt.app, issues.ToolPrefix, kind)
			if got != tt.want || ok != (tt.want != "") {
				t.Fatalf("MarkedPullRequestKey = %q, %t, want %q, %t", got, ok, tt.want, tt.want != "")
			}
		})
	}
}

func TestMarkedPullRequestsIncludesClosedAndMerged(t *testing.T) {
	const kind = "pull-request"
	marker := issues.Marker(issues.ToolPrefix, kind, "7/attempt")
	app := Actor{ID: 42}
	src := markedPullRequestSource{prs: []PR{
		{Number: 5, Author: app, State: "MERGED", Body: marker},
		{Number: 4, Author: Actor{ID: 7}, State: "OPEN", Body: marker},
		{Number: 3, Author: app, State: "OPEN", Body: marker + "\n\nMore text"},
		{Number: 2, Author: app, State: "CLOSED", Body: marker},
	}}
	got, err := MarkedPullRequests(t.Context(), src, "seter/issue-7", issues.ToolPrefix, kind)
	want := []Keyed{{ID: 2, Kind: kind, Key: "7/attempt"}, {ID: 5, Kind: kind, Key: "7/attempt"}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("MarkedPullRequests = %v, %v, want %v", got, err, want)
	}
}
