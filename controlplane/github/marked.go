package github

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/issues"
)

// AppCommentSource supplies fresh issue comments and the identity of their App author.
type AppCommentSource interface {
	AppAccountID(context.Context) (int64, error)
	IssueComments(context.Context, int) ([]Comment, error)
}

// MarkedComments returns App-authored comments with a matching footer, in ID order.
//
// Deliberate duplication: MarkedPullRequests also looks up App-authored
// footers in ID order. Share the lookup across object types in #745.
func MarkedComments(ctx context.Context, src AppCommentSource, n int, prefix string, kinds ...string) ([]Keyed, error) {
	return markedConversation(ctx, src, src.IssueComments, n, prefix, kinds)
}

// MarkedPRComments finds App-authored markers in a pull request conversation.
func MarkedPRComments(ctx context.Context, src interface {
	AppAccountID(context.Context) (int64, error)
	PRComments(context.Context, int) ([]Comment, error)
}, n int, prefix string, kinds ...string,
) ([]Keyed, error) {
	return markedConversation(ctx, src, src.PRComments, n, prefix, kinds)
}

func markedConversation(ctx context.Context, src interface {
	AppAccountID(context.Context) (int64, error)
}, read func(context.Context, int) ([]Comment, error), n int, prefix string, kinds []string,
) ([]Keyed, error) {
	app, err := markedAppID(ctx, src)
	if err != nil {
		return nil, err
	}
	comments, err := read(ctx, n)
	if err != nil {
		return nil, err
	}
	return KeyedComments(AppComments(comments, app), prefix, kinds...), nil
}

// AppPullRequestSource supplies fresh branch pull requests and their App author's identity.
type AppPullRequestSource interface {
	AppAccountID(context.Context) (int64, error)
	BranchPullRequests(context.Context, string) ([]PR, error)
}

// MarkedPullRequestKey is the single eligibility test for a recoverable attempt
// marker on an App-authored pull request, regardless of state. Any additional
// attribution checks belong here.
func MarkedPullRequestKey(pr PR, app int64, prefix, kind string) (string, bool) {
	if app <= 0 || pr.Author.ID != app {
		return "", false
	}
	return issues.MarkerKey(pr.Body, prefix, kind)
}

// MarkedPullRequests returns matching App-authored pull requests in number
// order, including ones since closed or merged.
//
// Deliberate duplication: MarkedComments and KeyedComments also traverse
// App-authored objects with footers and return them in ID order. Share the
// traversal across conversation types in #745.
func MarkedPullRequests(ctx context.Context, src AppPullRequestSource, branch, prefix, kind string) ([]Keyed, error) {
	app, err := markedAppID(ctx, src)
	if err != nil {
		return nil, err
	}
	prs, err := src.BranchPullRequests(ctx, branch)
	if err != nil {
		return nil, err
	}
	var objects []Keyed
	for _, pr := range prs {
		if key, ok := MarkedPullRequestKey(pr, app, prefix, kind); ok {
			objects = append(objects, Keyed{ID: int64(pr.Number), Kind: kind, Key: key})
		}
	}
	slices.SortFunc(objects, func(a, b Keyed) int { return cmp.Compare(a.ID, b.ID) })
	return objects, nil
}

func markedAppID(ctx context.Context, src interface {
	AppAccountID(context.Context) (int64, error)
},
) (int64, error) {
	app, err := src.AppAccountID(ctx)
	if err == nil && app <= 0 {
		err = fmt.Errorf("missing App account ID")
	}
	return app, err
}
