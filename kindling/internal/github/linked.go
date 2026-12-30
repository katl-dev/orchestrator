package github

import (
	"context"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// WorkRef identifies an issue or pull request by its repository and number.
type WorkRef struct {
	Repo   string
	Number int
}

// WorkLinks holds direct references in the rendered source and GitHub's
// backlink and manually linked pull request connections.
type WorkLinks struct {
	Outgoing     []WorkRef
	Backlinks    []WorkRef
	PullRequests []WorkRef
}

const workLinksQuery = `query($owner: String!, $name: String!, $n: Int!, $comments: Boolean!, $timeline: Boolean!, $prs: Boolean!, $userLinkedOnly: Boolean!, $commentAfter: String, $timelineAfter: String, $prAfter: String) {
  repository(owner: $owner, name: $name) {
    issue(number: $n) {
      author { __typename login }
      bodyHTML
      comments(first: 100, after: $commentAfter) @include(if: $comments) {
        pageInfo { hasNextPage endCursor }
        nodes { author { __typename login } body bodyHTML }
      }
      timelineItems(first: 100, after: $timelineAfter, itemTypes: [CROSS_REFERENCED_EVENT]) @include(if: $timeline) {
        pageInfo { hasNextPage endCursor }
        nodes { ... on CrossReferencedEvent {
          source {
            ... on Issue { number repository { nameWithOwner } }
            ... on PullRequest { number repository { nameWithOwner } }
          }
        } }
      }
      closedByPullRequestsReferences(first: 100, after: $prAfter, includeClosedPrs: true, userLinkedOnly: $userLinkedOnly) @include(if: $prs) {
        pageInfo { hasNextPage endCursor }
        nodes { number repository { nameWithOwner } }
      }
    }
  }
}`

type workNode struct {
	Number     int
	Repository struct{ NameWithOwner string }
}

func (n workNode) ref() WorkRef {
	return WorkRef{Repo: strings.ToLower(n.Repository.NameWithOwner), Number: n.Number}
}

type workPage[T any] struct {
	PageInfo gqlPage
	Nodes    []T
}

func (c *Client) LinkedWork(ctx context.Context, n int, admittedBody func(string) bool, admittedComment func(Comment) bool) (WorkLinks, error) {
	return c.linkedWork(ctx, n, admittedBody, admittedComment, true, true)
}

// ClosingPullRequests reads GitHub's closing references, including those
// established by closing keywords. A plain backlink is not a closing reference.
func (c *Client) ClosingPullRequests(ctx context.Context, n int) ([]WorkRef, error) {
	links, err := c.linkedWork(ctx, n, nil, nil, false, false)
	return links.PullRequests, err
}

func (c *Client) linkedWork(ctx context.Context, n int, admittedBody func(string) bool, admittedComment func(Comment) bool, timeline, userLinkedOnly bool) (WorkLinks, error) {
	var links WorkLinks
	vars := map[string]any{"n": n, "comments": admittedComment != nil, "timeline": timeline, "prs": true, "userLinkedOnly": userLinkedOnly}
	for first := true; vars["comments"] == true || vars["timeline"] == true || vars["prs"] == true; first = false {
		var resp struct {
			Repository struct {
				Issue struct {
					Author   *gqlActor
					BodyHTML string
					Comments workPage[struct {
						Author   *gqlActor
						Body     string
						BodyHTML string
					}]
					TimelineItems                  workPage[struct{ Source workNode }]
					ClosedByPullRequestsReferences workPage[workNode]
				}
			}
		}
		if err := c.query(ctx, workLinksQuery, vars, &resp); err != nil {
			return links, err
		}
		i := resp.Repository.Issue
		if first && admittedBody != nil && admittedBody(i.Author.user().Login) {
			links.Outgoing = append(links.Outgoing, renderedWorkRefs(i.BodyHTML)...)
		}
		for _, cm := range i.Comments.Nodes {
			if admittedComment != nil && admittedComment(Comment{User: cm.Author.user(), Body: cm.Body}) {
				links.Outgoing = append(links.Outgoing, renderedWorkRefs(cm.BodyHTML)...)
			}
		}
		for _, event := range i.TimelineItems.Nodes {
			links.Backlinks = append(links.Backlinks, event.Source.ref())
		}
		for _, p := range i.ClosedByPullRequestsReferences.Nodes {
			links.PullRequests = append(links.PullRequests, p.ref())
		}
		vars["comments"], vars["commentAfter"] = i.Comments.PageInfo.HasNextPage, i.Comments.PageInfo.EndCursor
		vars["timeline"], vars["timelineAfter"] = i.TimelineItems.PageInfo.HasNextPage, i.TimelineItems.PageInfo.EndCursor
		vars["prs"], vars["prAfter"] = i.ClosedByPullRequestsReferences.PageInfo.HasNextPage, i.ClosedByPullRequestsReferences.PageInfo.EndCursor
	}
	return links, nil
}

var workRepoRE = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

func renderedWorkRefs(rendered string) []WorkRef {
	tokens := html.NewTokenizer(strings.NewReader(rendered))
	var refs []WorkRef
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			return refs
		case html.StartTagToken:
			tag := tokens.Token()
			if tag.Data != "a" {
				continue
			}
			for _, a := range tag.Attr {
				if a.Key != "href" {
					continue
				}
				u, err := url.Parse(a.Val)
				if err != nil || u.Host != "" && !strings.EqualFold(u.Host, "github.com") {
					continue
				}
				parts := strings.Split(strings.Trim(u.Path, "/"), "/")
				if len(parts) < 4 || parts[2] != "issues" && parts[2] != "pull" {
					continue
				}
				repo := strings.ToLower(parts[0] + "/" + parts[1])
				if n, err := strconv.Atoi(parts[3]); err == nil && n > 0 && workRepoRE.MatchString(repo) && parts[1] != "." && parts[1] != ".." {
					refs = append(refs, WorkRef{Repo: repo, Number: n})
				}
			}
		}
	}
}

// WorkIssue reads the issues API representation of either kind of work.
func (c *Client) WorkIssue(ctx context.Context, ref WorkRef) (Issue, error) {
	if strings.EqualFold(ref.Repo, c.Repo) {
		return c.Issue(ctx, ref.Number)
	}
	return c.issue(ctx, ref.Repo, ref.Number)
}

// RepositoryOf returns the repository identity of a dependency endpoint.
func (c *Client) RepositoryOf(i Issue) string {
	if i.RepositoryURL != "" {
		if _, repo, ok := strings.Cut(i.RepositoryURL, "/repos/"); ok {
			return strings.ToLower(repo)
		}
	}
	return strings.ToLower(c.Repo)
}

// MergedClosingPRs returns the merged pull requests of this repository that
// close issue n.
func (c *Client) MergedClosingPRs(ctx context.Context, n int) ([]PR, error) {
	refs, err := c.ClosingPullRequests(ctx, n)
	if err != nil {
		return nil, err
	}
	var prs []PR
	for _, ref := range refs {
		if !strings.EqualFold(ref.Repo, c.Repo) || ref.Number <= 0 {
			continue
		}
		pr, err := c.PR(ctx, ref.Number)
		if IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if pr.Merged && pr.MergeCommitSHA != "" {
			prs = append(prs, *pr)
		}
	}
	return prs, nil
}

// OpenDependants returns the open issues of this repository that issue n blocks.
func (c *Client) OpenDependants(ctx context.Context, n int) ([]Issue, error) {
	all, err := c.Blocking(ctx, n)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(i Issue) bool {
		return i.State != "open" || i.PullRequest != nil || !strings.EqualFold(c.RepositoryOf(i), c.Repo)
	}), nil
}
