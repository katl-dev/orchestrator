package github

import (
	"context"
	"encoding/json"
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

// Reviews holds a pull request's submitted reviews and its review text. Unread
// counts review comments that did not fit the nested page, which the caller
// treats as withheld text.
type Reviews struct {
	Submitted []Review
	Comments  []Comment
	Unread    int
}

// Review is a submitted review's current state and original attribution.
type Review struct {
	State       string
	CommitOID   string
	AuthorID    int64
	SubmittedAt time.Time
}

// commentFields reads the full-width ID, because databaseId is a 32-bit Int
// and GitHub's comment IDs exceed it.
const commentFields = `fullDatabaseId body createdAt lastEditedAt author ` + actorFields + ` editor ` + actorFields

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
					state submittedAt commit { oid }
					comments(first: 100) { totalCount nodes { ` + commentFields + ` } }
				}
			}
		}
	}
}`

type graphComment struct {
	FullDatabaseID json.Number // A BigInt, which GraphQL serialises as a string.
	Body           string
	CreatedAt      time.Time
	LastEditedAt   time.Time
	Author, Editor graphActor
}

type graphReview struct {
	graphComment
	Comments    connection[graphComment]
	State       string
	SubmittedAt time.Time
	Commit      struct{ OID string }
}

// comment converts a node. A node with no usable ID is an error, because a
// comment that cannot be identified cannot be told apart from another.
func (c graphComment) comment(kind string) (Comment, error) {
	id, err := c.FullDatabaseID.Int64()
	if err != nil || id <= 0 {
		return Comment{}, fmt.Errorf("GitHub %s has no usable ID", kind)
	}
	return Comment{
		ID: id, Kind: kind, Body: c.Body, Author: c.Author.actor(), CreatedAt: c.CreatedAt,
		Edit: Attribution{Actor: c.Editor.actor(), At: c.LastEditedAt, Edited: c.Editor.present() || !c.LastEditedAt.IsZero()},
	}, nil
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
	cursors := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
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
			comment, err := node.comment(KindIssueComment)
			if err != nil {
				return nil, err
			}
			comments = append(comments, comment)
		}
		next, err := nextPage(thread.Comments.PageInfo, cursors)
		if err != nil || next == nil {
			return comments, err
		}
		after = next
	}
}

// PRReviews reads the submitted reviews and review text of a pull request.
func (c *Client) PRReviews(ctx context.Context, n int) (Reviews, error) {
	var result Reviews
	var after *string
	cursors := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return Reviews{}, err
		}
		data, err := graphQuery[struct {
			PullRequest *struct{ Reviews connection[graphReview] }
		}](ctx, c, reviewsQuery, map[string]any{"number": n, "after": after})
		if err != nil {
			return Reviews{}, err
		}
		if data.PullRequest == nil {
			return Reviews{}, ErrNotFound
		}
		for _, review := range data.PullRequest.Reviews.Nodes {
			body, err := review.comment(KindReview)
			if err != nil {
				return Reviews{}, err
			}
			result.Comments = append(result.Comments, body)
			if !review.SubmittedAt.IsZero() {
				result.Submitted = append(result.Submitted, Review{
					State: review.State, CommitOID: review.Commit.OID,
					AuthorID: body.Author.ID, SubmittedAt: review.SubmittedAt,
				})
			}
			for _, node := range review.Comments.Nodes {
				nested, err := node.comment(KindReviewComment)
				if err != nil {
					return Reviews{}, err
				}
				result.Comments = append(result.Comments, nested)
			}
			// A count above the nodes returned is text this read did not see.
			if missing := review.Comments.TotalCount - len(review.Comments.Nodes); missing > 0 {
				result.Unread += missing
			}
		}
		next, err := nextPage(data.PullRequest.Reviews.PageInfo, cursors)
		if err != nil || next == nil {
			return result, err
		}
		after = next
	}
}

// nextPage returns the cursor of the following page, or nil after the last.
// A cursor seen before means the pages loop.
func nextPage(info pageInfo, seen map[string]bool) (*string, error) {
	if !info.HasNextPage {
		return nil, nil
	}
	if info.EndCursor == "" || seen[info.EndCursor] {
		return nil, errors.New("GitHub pagination cursor did not advance")
	}
	seen[info.EndCursor] = true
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
	var app struct{ Slug string }
	if err := c.auth.readApp(ctx, &app); err != nil {
		return 0, err
	}
	if app.Slug == "" {
		return 0, errors.New("GitHub returned no App slug")
	}
	// The user lookup is not an App endpoint: it takes the installation token,
	// which the client's transport attaches.
	var bot struct{ ID int64 }
	target := c.baseURL + "/users/" + url.PathEscape(app.Slug+"[bot]")
	if err := c.getJSON(ctx, target, &bot); err != nil {
		return 0, err
	}
	if bot.ID <= 0 {
		return 0, errors.New("GitHub returned no App account ID")
	}
	c.accountID = bot.ID
	return bot.ID, nil
}

func (c *Client) getJSON(ctx context.Context, target string, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	response, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if err := c.auth.responseError(response); err != nil {
		return err
	}
	return json.NewDecoder(response.Body).Decode(result)
}
