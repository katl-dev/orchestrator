package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Comment kinds, as the admission rule names the texts it covers.
const (
	KindIssueComment  = "issue_comment"
	KindReview        = "review"
	KindReviewComment = "review_comment"
)

// Comment is a comment, a review body or a review comment with the attribution
// the admission rule needs. Edit is zero when GitHub records no edit.
type Comment struct {
	ID        int64
	Kind      string
	Body      string
	Author    Actor
	Edit      Attribution
	CreatedAt time.Time
}

// Reviews are a pull request's review bodies and review comments. Unread counts
// review comments that did not fit the nested page, which the caller treats as
// withheld text.
type Reviews struct {
	Comments []Comment
	Unread   int
}

const (
	commentPageSize = 100
	// A thread with more comments than this is an error, never a partial read.
	commentMaxPages = 20
)

const commentFields = `databaseId body createdAt lastEditedAt author ` + actorFields + ` editor ` + actorFields

const issueCommentsQuery = `query IssueComments($owner: String!, $repo: String!, $number: Int!, $after: String) {
	repository(owner: $owner, name: $repo) {
		issue(number: $number) {
			comments(first: 100, after: $after) {
				pageInfo { hasNextPage endCursor }
				nodes { ` + commentFields + ` }
			}
		}
	}
}`

const prCommentsQuery = `query PRComments($owner: String!, $repo: String!, $number: Int!, $after: String) {
	repository(owner: $owner, name: $repo) {
		pullRequest(number: $number) {
			comments(first: 100, after: $after) {
				pageInfo { hasNextPage endCursor }
				nodes { ` + commentFields + ` }
			}
		}
	}
}`

const reviewsQuery = `query Reviews($owner: String!, $repo: String!, $number: Int!, $after: String) {
	repository(owner: $owner, name: $repo) {
		pullRequest(number: $number) {
			reviews(first: 100, after: $after) {
				pageInfo { hasNextPage endCursor }
				nodes {
					` + commentFields + `
					comments(first: 100) { totalCount nodes { ` + commentFields + ` } }
				}
			}
		}
	}
}`

type graphComment struct {
	DatabaseID     int64
	Body           string
	CreatedAt      time.Time
	LastEditedAt   time.Time
	Author, Editor graphActor
	Comments       connection[graphComment]
}

func (c graphComment) comment(kind string) Comment {
	return Comment{
		ID: c.DatabaseID, Kind: kind, Body: c.Body, Author: c.Author.actor(), CreatedAt: c.CreatedAt,
		Edit: Attribution{Actor: c.Editor.actor(), At: c.LastEditedAt},
	}
}

// IssueComments reads every comment of an issue. It reads GitHub at the time
// of the call and keeps nothing.
func (c *Client) IssueComments(ctx context.Context, n int) ([]Comment, error) {
	return c.conversation(ctx, n, false)
}

// PRComments reads every conversation comment of a pull request.
func (c *Client) PRComments(ctx context.Context, n int) ([]Comment, error) {
	return c.conversation(ctx, n, true)
}

func (c *Client) conversation(ctx context.Context, n int, pr bool) ([]Comment, error) {
	query := issueCommentsQuery
	if pr {
		query = prCommentsQuery
	}
	var comments []Comment
	var after *string
	for page := 0; ; page++ {
		if page == commentMaxPages {
			return nil, fmt.Errorf("#%d has more than %d comments", n, commentMaxPages*commentPageSize)
		}
		data, err := graphQuery[struct {
			Issue, PullRequest *struct{ Comments connection[graphComment] }
		}](ctx, c, query, map[string]any{"number": n, "after": after})
		if err != nil {
			return nil, err
		}
		thread := data.Issue
		if pr {
			thread = data.PullRequest
		}
		if thread == nil {
			return nil, ErrNotFound
		}
		for _, node := range thread.Comments.Nodes {
			comments = append(comments, node.comment(KindIssueComment))
		}
		next, err := nextPage(thread.Comments.PageInfo, after)
		if err != nil || next == nil {
			return comments, err
		}
		after = next
	}
}

// PRReviews reads every review body and review comment of a pull request.
func (c *Client) PRReviews(ctx context.Context, n int) (Reviews, error) {
	var result Reviews
	var after *string
	for page := 0; ; page++ {
		if page == commentMaxPages {
			return Reviews{}, fmt.Errorf("pull request #%d has more than %d reviews", n, commentMaxPages*commentPageSize)
		}
		data, err := graphQuery[struct {
			PullRequest *struct{ Reviews connection[graphComment] }
		}](ctx, c, reviewsQuery, map[string]any{"number": n, "after": after})
		if err != nil {
			return Reviews{}, err
		}
		if data.PullRequest == nil {
			return Reviews{}, ErrNotFound
		}
		for _, review := range data.PullRequest.Reviews.Nodes {
			result.Comments = append(result.Comments, review.comment(KindReview))
			for _, nested := range review.Comments.Nodes {
				result.Comments = append(result.Comments, nested.comment(KindReviewComment))
			}
			// A count above the nodes returned is text this read did not see.
			if missing := review.Comments.TotalCount - len(review.Comments.Nodes); missing > 0 {
				result.Unread += missing
			}
		}
		next, err := nextPage(data.PullRequest.Reviews.PageInfo, after)
		if err != nil || next == nil {
			return result, err
		}
		after = next
	}
}

// nextPage returns the cursor of the following page, or nil after the last.
func nextPage(info pageInfo, current *string) (*string, error) {
	if !info.HasNextPage {
		return nil, nil
	}
	if info.EndCursor == "" || (current != nil && *current == info.EndCursor) {
		return nil, errors.New("GitHub comment cursor did not advance")
	}
	return &info.EndCursor, nil
}

// AppAccountID returns the account ID of the App's bot user, which is the ID
// GitHub records as the actor of what the App posts. The App's own ID is
// another number and is never compared with an actor. Only a successful read
// is kept, so a failure leaves the caller with an error and no App text is
// admitted on that pass.
func (c *Client) AppAccountID(ctx context.Context) (int64, error) {
	c.accountMu.Lock()
	defer c.accountMu.Unlock()
	if c.accountID != 0 {
		return c.accountID, nil
	}
	if err := c.auth.limited(); err != nil {
		return 0, err
	}
	jwt, err := c.auth.jwt()
	if err != nil {
		return 0, err
	}
	var app struct{ Slug string }
	if err := c.auth.appRequest(ctx, http.MethodGet, "/app", jwt, nil, &app); err != nil {
		return 0, err
	}
	if app.Slug == "" {
		return 0, errors.New("GitHub returned no App slug")
	}
	var bot struct{ ID int64 }
	if err := c.auth.appRequest(ctx, http.MethodGet, "/users/"+url.PathEscape(app.Slug+"[bot]"), jwt, nil, &bot); err != nil {
		return 0, err
	}
	if bot.ID <= 0 {
		return 0, errors.New("GitHub returned no App account ID")
	}
	c.accountID = bot.ID
	return bot.ID, nil
}
