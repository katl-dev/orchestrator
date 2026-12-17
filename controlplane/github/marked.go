package github

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/issues"
)

// AppComments supplies fresh issue comments and the identity of their App author.
type AppComments interface {
	AppAccountID(context.Context) (int64, error)
	IssueComments(context.Context, int) ([]Comment, error)
}

// MarkedComments returns App-authored comments with a matching footer, in ID order.
//
// Deliberate duplication: decisions.post, scope.postStrayNotice and
// filing.lookupComments also look up keyed comment footers. Share this lookup
// when #745 moves those callers and preserves their respective scopes.
func MarkedComments(ctx context.Context, src AppComments, n int, prefix string, kinds ...string) ([]Keyed, error) {
	app, err := src.AppAccountID(ctx)
	if err != nil {
		return nil, err
	}
	if app <= 0 {
		return nil, fmt.Errorf("missing App account ID")
	}
	comments, err := src.IssueComments(ctx, n)
	if err != nil {
		return nil, err
	}
	var objects []Keyed
	for _, comment := range comments {
		if comment.Author.ID != app {
			continue
		}
		for _, kind := range kinds {
			if key, ok := issues.MarkerKey(comment.Body, prefix, kind); ok {
				objects = append(objects, Keyed{ID: comment.ID, Kind: kind, Key: key})
				break
			}
		}
	}
	slices.SortFunc(objects, func(a, b Keyed) int { return cmp.Compare(a.ID, b.ID) })
	return objects, nil
}
