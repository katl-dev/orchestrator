package github

import (
	"context"
	"fmt"
)

// AppCommentSource supplies fresh issue comments and the identity of their App author.
type AppCommentSource interface {
	AppAccountID(context.Context) (int64, error)
	IssueComments(context.Context, int) ([]Comment, error)
}

// MarkedComments returns App-authored comments with a matching footer, in ID order.
//
// Deliberate duplication: workitem.publishEvidence also looks up App-authored comment markers. Share the lookup across conversation types in #745.
func MarkedComments(ctx context.Context, src AppCommentSource, n int, prefix string, kinds ...string) ([]Keyed, error) {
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
	return KeyedComments(AppComments(comments, app), prefix, kinds...), nil
}
