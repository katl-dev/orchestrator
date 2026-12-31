package github

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/issues"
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
	State     string // Set only for reviews.
	Body      string
	URL       string
	Author    Actor
	Edit      Attribution
	CreatedAt time.Time
}

// AppComments keeps only comments authored by the known App account. A marker
// from another account is a forgery and must never be checkpointed or retired.
func AppComments(comments []Comment, app int64) []Comment {
	if app == 0 {
		return nil
	}
	var own []Comment
	for _, comment := range comments {
		if comment.Author.ID == app {
			own = append(own, comment)
		}
	}
	return own
}

// KeyedComments matches each footer against kinds in order. The input must
// already have passed AppComments. ID order lets KeyedCreate keep the lowest ID.
func KeyedComments(comments []Comment, prefix string, kinds ...string) []Keyed {
	var objects []Keyed
	for _, comment := range comments {
		for _, kind := range kinds {
			if key, ok := issues.MarkerKey(comment.Body, prefix, kind); ok {
				objects = append(objects, Keyed{ID: comment.ID, Kind: kind, Key: key})
				break
			}
		}
	}
	slices.SortFunc(objects, func(a, b Keyed) int { return cmp.Compare(a.ID, b.ID) })
	return objects
}

// Reviews are a pull request's review bodies and review comments. Unread counts
// review comments that did not fit the nested page, which the caller treats as
// withheld text.
type Reviews struct {
	Comments []Comment
	Unread   int
}

// commentFields reads the full-width ID, because databaseId is a 32-bit Int
// and GitHub's comment IDs exceed it.
const commentFields = `fullDatabaseId body url createdAt lastEditedAt author ` + actorFields + ` editor ` + actorFields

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
					state ` + commentFields + `
					comments(first: 100) { totalCount nodes { ` + commentFields + ` } }
				}
			}
		}
	}
}`

type graphComment struct {
	State          string
	FullDatabaseID json.Number // A BigInt, which GraphQL serialises as a string.
	Body           string
	URL            string
	CreatedAt      time.Time
	LastEditedAt   time.Time
	Author, Editor graphActor
	Comments       connection[graphComment]
}

// comment converts a node. A node with no usable ID is an error, because a
// comment that cannot be identified cannot be told apart from another.
func (c graphComment) comment(kind string) (Comment, error) {
	id, err := c.FullDatabaseID.Int64()
	if err != nil || id <= 0 {
		return Comment{}, fmt.Errorf("GitHub %s has no usable ID", kind)
	}
	return Comment{
		ID:        id,
		Kind:      kind,
		Body:      c.Body,
		URL:       c.URL,
		Author:    c.Author.actor(),
		CreatedAt: c.CreatedAt,
		Edit:      Attribution{Actor: c.Editor.actor(), At: c.LastEditedAt, Edited: c.Editor.present() || !c.LastEditedAt.IsZero()},
	}, nil
}

// IssueComments reads every comment of an issue. It reads GitHub at the time
// of the call and keeps nothing.
func (c *Client) IssueComments(ctx context.Context, n int) ([]Comment, error) {
	return c.conversation(ctx, n, false)
}

// IssueComment reads a checkpointed comment directly, including after a
// manual edit removes its marker. Only a definitive 404 confirms deletion.
func (c *Client) IssueComment(ctx context.Context, id int64) (Comment, error) {
	var response struct {
		ID      int64
		Body    string
		HTMLURL string `json:"html_url"`
		User    Actor
	}
	err := c.getJSON(ctx, c.repoURL(fmt.Sprintf("/issues/comments/%d", id)), &response)
	var status *StatusError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		return Comment{}, ErrNotFound
	}
	if err == nil && response.ID != id {
		return Comment{}, fmt.Errorf("GitHub returned comment %d for checkpoint %d", response.ID, id)
	}
	return Comment{ID: response.ID, Body: response.Body, URL: response.HTMLURL, Author: response.User}, err
}

// IssueCommentHTMLURL links to an issue conversation's checkpointed comment.
func IssueCommentHTMLURL(repository string, issue int, id int64) string {
	return fmt.Sprintf("https://github.com/%s/issues/%d#issuecomment-%d", repository, issue, id)
}

// CreateComment posts an issue comment and returns its database ID.
//
// Deliberate duplication: CreateComment in kindling/internal/github/github.go
// also creates a conversation comment. Share the write with a common REST transport.
func (c *Client) CreateComment(ctx context.Context, n int, body string) (int64, error) {
	var result struct{ ID int64 }
	_, err := c.restJSON(ctx, http.MethodPost, c.issueURL(n)+"/comments", map[string]string{"body": body}, &result)
	if err == nil && result.ID <= 0 {
		err = errors.New("GitHub returned no comment ID")
	}
	return result.ID, err
}

// UpdateComment rewrites the addressed comment. Repeating the same body is safe.
//
// Deliberate duplication: UpdateComment in kindling/internal/github/github.go
// also rewrites a conversation comment. Share the write with a common REST transport.
func (c *Client) UpdateComment(ctx context.Context, id int64, body string) error {
	_, err := c.restJSON(ctx, http.MethodPatch, c.repoURL(fmt.Sprintf("/issues/comments/%d", id)), map[string]string{"body": body}, nil)
	return err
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

// PRReviews reads every review body and review comment of a pull request.
func (c *Client) PRReviews(ctx context.Context, n int) (Reviews, error) {
	var result Reviews
	var after *string
	cursors := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return Reviews{}, err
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
			body, err := review.comment(KindReview)
			if err != nil {
				return Reviews{}, err
			}
			body.State = review.State
			result.Comments = append(result.Comments, body)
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
//
// Deliberate duplication: readPages in internal/issuegraph/read.go also
// rejects missing and repeated cursors. Sharing here would couple the CLI to
// the App client. A third user outside this package would justify joining them.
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
	id, _, err := c.appAccount(ctx)
	return id, err
}

// AppLogin returns the App's bot login, as used in GitHub issue searches.
func (c *Client) AppLogin(ctx context.Context) (string, error) {
	_, slug, err := c.appAccount(ctx)
	if err != nil {
		return "", err
	}
	return appLogin(slug), nil
}

func appLogin(slug string) string { return slug + "[bot]" }

func (c *Client) appAccount(ctx context.Context) (int64, string, error) {
	select {
	case c.accountLookup <- struct{}{}:
		defer func() { <-c.accountLookup }()
	case <-ctx.Done():
		return 0, "", ctx.Err()
	}
	if c.accountID != 0 {
		return c.accountID, c.accountSlug, nil
	}
	var app struct{ Slug string }
	if err := c.auth.readApp(ctx, &app); err != nil {
		return 0, "", err
	}
	if app.Slug == "" {
		return 0, "", errors.New("GitHub returned no App slug")
	}
	// The user lookup is not an App endpoint: it takes the installation token,
	// which the client's transport attaches.
	var bot struct{ ID int64 }
	target := c.baseURL + "/users/" + url.PathEscape(appLogin(app.Slug))
	if err := c.getJSON(ctx, target, &bot); err != nil {
		return 0, "", err
	}
	if bot.ID <= 0 {
		return 0, "", errors.New("GitHub returned no App account ID")
	}
	c.accountID, c.accountSlug = bot.ID, app.Slug
	return bot.ID, app.Slug, nil
}
