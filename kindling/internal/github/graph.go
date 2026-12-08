package github

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The GraphQL reads below fetch in one request what the REST endpoints take
// one request each for. They return the same types, with GraphQL's values
// mapped to what the REST API says, so callers cannot tell the two apart.
//
// Each connection is read to a fixed size. A connection that does not fit is
// read again over REST rather than truncated, except labels: an issue carries
// far fewer than a page of them.

const (
	issueFields   = `fullDatabaseId number updatedAt title state stateReason issueType { name } subIssuesSummary { total } parent { number repository { nameWithOwner } } author { __typename login } labels(first: 50) { nodes { name } } issueDependenciesSummary { blockedBy }`
	blockerFields = `blockedBy(first: 50) { pageInfo { hasNextPage } nodes { ` + issueFields + ` } }`
	// The poll reads a blocker's identity and state only. Its full fields would
	// be charged once per possible blocker of every listed issue, about 50
	// points a page instead of 2, and an open blocker here is listed anyway.
	blockerRefFields = `blockedBy(first: 50) { pageInfo { hasNextPage } nodes { fullDatabaseId number state repository { nameWithOwner } } }`
	commentFields    = `comments(first: 100) { pageInfo { hasNextPage } nodes { fullDatabaseId author { __typename login } body url createdAt } }`
)

type gqlPage struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type gqlActor struct {
	Type  string `json:"__typename"`
	Login string `json:"login"`
}

// user names the actor as REST does, which gives an app's login a [bot]
// suffix that GraphQL leaves off. A deleted account has no actor.
func (a *gqlActor) user() User {
	switch {
	case a == nil:
		return User{}
	case a.Type == "Bot":
		return User{Login: a.Login + "[bot]"}
	}
	return User{Login: a.Login}
}

type gqlIssue struct {
	FullDatabaseID string    `json:"fullDatabaseId"`
	Number         int       `json:"number"`
	Title          string    `json:"title"`
	Body           string    `json:"body"`
	State          string    `json:"state"`
	StateReason    string    `json:"stateReason"`
	UpdatedAt      time.Time `json:"updatedAt"`
	SubIssues      struct {
		Total int `json:"total"`
	} `json:"subIssuesSummary"`
	Parent *struct {
		Number     int `json:"number"`
		Repository struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"repository"`
	} `json:"parent"`
	Type   *IssueType `json:"issueType"`
	Author *gqlActor  `json:"author"`
	Labels struct {
		Nodes []Label `json:"nodes"`
	} `json:"labels"`
	Dependencies struct {
		BlockedBy int `json:"blockedBy"`
	} `json:"issueDependenciesSummary"`
	Repository *struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"` // read only for a blocker reference
	BlockedBy struct {
		PageInfo gqlPage    `json:"pageInfo"`
		Nodes    []gqlIssue `json:"nodes"`
	} `json:"blockedBy"`
}

func (g gqlIssue) issue(repo string) (Issue, error) {
	id, err := strconv.ParseInt(g.FullDatabaseID, 10, 64)
	if err != nil {
		return Issue{}, fmt.Errorf("issue %d id %q: %w", g.Number, g.FullDatabaseID, err)
	}
	i := Issue{
		ID: id, Number: g.Number, Title: g.Title, Body: g.Body,
		State: strings.ToLower(g.State), StateReason: strings.ToLower(g.StateReason), UpdatedAt: g.UpdatedAt,
		User: g.Author.user(), Labels: g.Labels.Nodes,
		Dependencies: Dependencies{BlockedBy: g.Dependencies.BlockedBy},
		SubIssues:    SubIssuesSummary{Total: g.SubIssues.Total},
		Type:         g.Type,
	}
	if g.Parent != nil && strings.EqualFold(g.Parent.Repository.NameWithOwner, repo) {
		i.Parent = g.Parent.Number
	}
	return i, nil
}

// openBlockers returns the open issues blocking g, reading them over REST when
// they do not fit the page the query read.
func (c *Client) openBlockers(ctx context.Context, g gqlIssue) ([]Issue, error) {
	var all []Issue
	if g.BlockedBy.PageInfo.HasNextPage {
		var err error
		if all, err = c.BlockedBy(ctx, g.Number); err != nil {
			return nil, err
		}
	} else {
		for _, b := range g.BlockedBy.Nodes {
			i, err := b.issue(c.Repo)
			if err != nil {
				return nil, err
			}
			all = append(all, i)
		}
	}
	return slices.DeleteFunc(all, func(b Issue) bool { return b.State != "open" }), nil
}

type gqlComments struct {
	PageInfo gqlPage `json:"pageInfo"`
	Nodes    []struct {
		FullDatabaseID string    `json:"fullDatabaseId"`
		Author         *gqlActor `json:"author"`
		Body           string    `json:"body"`
		URL            string    `json:"url"`
		CreatedAt      time.Time `json:"createdAt"`
	} `json:"nodes"`
}

// comments returns the comments on issue or pull request n, reading them over
// REST when they do not fit the page the query read.
func (c *Client) comments(ctx context.Context, n int, g gqlComments) ([]Comment, error) {
	if g.PageInfo.HasNextPage {
		return c.Comments(ctx, n)
	}
	all := make([]Comment, 0, len(g.Nodes))
	for _, cm := range g.Nodes {
		id, err := strconv.ParseInt(cm.FullDatabaseID, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("comment on %d id %q: %w", n, cm.FullDatabaseID, err)
		}
		all = append(all, Comment{ID: id, User: cm.Author.user(), Body: cm.Body, HTMLURL: cm.URL, CreatedAt: cm.CreatedAt})
	}
	return all, nil
}

func (c *Client) query(ctx context.Context, query string, vars map[string]any, response any) error {
	owner, name, _ := strings.Cut(c.Repo, "/")
	vars["owner"], vars["name"] = owner, name
	if err := c.graphQL.DoWithContext(ctx, query, vars, response); err != nil {
		return fmt.Errorf("graphql: %w", err)
	}
	return nil
}

const openIssueGraphQuery = `query($owner: String!, $name: String!, $labels: [String!], $after: String) {
  repository(owner: $owner, name: $name) {
    issues(first: 100, after: $after, states: OPEN, labels: $labels, orderBy: {field: CREATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes { ` + issueFields + ` body ` + blockerRefFields + ` }
    }
  }
}`

// OpenIssueGraph lists the open issues carrying every label given, newest
// first as OpenIssues does, with the open issues blocking each one that has
// any. A blocker is taken from the listing when it is there, and read over
// REST otherwise.
func (c *Client) OpenIssueGraph(ctx context.Context, labels []string) ([]Issue, map[int][]Issue, error) {
	var issues []Issue
	blockers := map[int][]Issue{}
	refs := map[int][]gqlIssue{}
	listed := map[int64]Issue{} // every issue the query returned, by ID
	vars := map[string]any{}
	if len(labels) > 0 {
		// GraphQL selects issues with any of the labels, so carrying them all is
		// checked here.
		vars["labels"] = labels
	}
	for {
		var resp struct {
			Repository struct {
				Issues struct {
					PageInfo gqlPage    `json:"pageInfo"`
					Nodes    []gqlIssue `json:"nodes"`
				} `json:"issues"`
			} `json:"repository"`
		}
		if err := c.query(ctx, openIssueGraphQuery, vars, &resp); err != nil {
			return nil, nil, err
		}
		for _, g := range resp.Repository.Issues.Nodes {
			i, err := g.issue(c.Repo)
			if err != nil {
				return nil, nil, err
			}
			listed[i.ID] = i
			if slices.ContainsFunc(labels, func(l string) bool { return !i.HasLabel(l) }) {
				continue
			}
			issues = append(issues, i)
			switch {
			case i.Dependencies.BlockedBy == 0:
			case g.BlockedBy.PageInfo.HasNextPage:
				all, err := c.BlockedBy(ctx, i.Number)
				if err != nil {
					return nil, nil, err
				}
				blockers[i.Number] = slices.DeleteFunc(all, func(b Issue) bool { return b.State != "open" })
			default:
				refs[i.Number] = g.BlockedBy.Nodes
			}
		}
		page := resp.Repository.Issues.PageInfo
		if !page.HasNextPage {
			break
		}
		vars["after"] = page.EndCursor
	}

	for n, rs := range refs {
		for _, r := range rs {
			if r.State != "OPEN" {
				continue
			}
			b, err := c.blockerOf(ctx, r, listed)
			if err != nil {
				return nil, nil, err
			}
			if b.State == "open" {
				blockers[n] = append(blockers[n], b)
			}
		}
	}
	return issues, blockers, nil
}

// blockerOf resolves a blocker reference to the issue: from listed, which holds
// the issues the poll read by ID, or over REST when it is not there, such as an
// issue in another repository.
func (c *Client) blockerOf(ctx context.Context, r gqlIssue, listed map[int64]Issue) (Issue, error) {
	id, err := strconv.ParseInt(r.FullDatabaseID, 10, 64)
	if err != nil {
		return Issue{}, fmt.Errorf("blocker %d id %q: %w", r.Number, r.FullDatabaseID, err)
	}
	if i, ok := listed[id]; ok {
		return i, nil
	}
	repo := c.Repo
	if r.Repository != nil {
		repo = r.Repository.NameWithOwner
	}
	i, err := c.issue(ctx, repo, r.Number)
	if err == nil && i.ID != id {
		err = fmt.Errorf("blocker %s#%d has id %d, want %d", repo, r.Number, i.ID, id)
	}
	return i, err
}

const issueGraphQuery = `query($owner: String!, $name: String!, $n: Int!) {
  repository(owner: $owner, name: $name) {
    issue(number: $n) { ` + issueFields + ` ` + blockerFields + ` }
  }
}`

// IssueGraph reads issue n with the open issues blocking it, as
// OpenIssueGraph reads each issue.
func (c *Client) IssueGraph(ctx context.Context, n int) (Issue, []Issue, error) {
	var resp struct {
		Repository struct {
			Issue gqlIssue `json:"issue"`
		} `json:"repository"`
	}
	if err := c.query(ctx, issueGraphQuery, map[string]any{"n": n}, &resp); err != nil {
		return Issue{}, nil, err
	}
	g := resp.Repository.Issue
	i, err := g.issue(c.Repo)
	if err != nil {
		return Issue{}, nil, err
	}
	blockers, err := c.openBlockers(ctx, g)
	return i, blockers, err
}

// Observation is what one request reads of an issue and of the pull requests
// from its branch.
type Observation struct {
	Issue      Issue
	Blockers   []Issue // the open ones
	BranchHead string  // the commit the branch points at, or empty when it does not exist
	PR         *PR     // as PRForBranch chooses it
	PRComments []Comment
}

const observeQuery = `query($owner: String!, $name: String!, $n: Int!, $branch: String!, $ref: String!) {
  repository(owner: $owner, name: $name) {
    issue(number: $n) { ` + issueFields + ` body ` + blockerFields + ` }
    ref(qualifiedName: $ref) { target { oid } }
    pullRequests(first: 20, headRefName: $branch, orderBy: {field: CREATED_AT, direction: DESC}) {
      nodes {
        number id body state isDraft merged mergedAt headRefName headRefOid url mergeable mergeStateStatus
        headRepositoryOwner { login }
        labels(first: 50) { nodes { name } }
        ` + commentFields + `
      }
    }
  }
}`

// Observe reads issue n, its open blockers, where branch points,
// and the pull request from branch with its comments.
func (c *Client) Observe(ctx context.Context, n int, branch string) (Observation, error) {
	var resp struct {
		Repository struct {
			Issue gqlIssue `json:"issue"`
			Ref   *struct {
				Target struct {
					OID string `json:"oid"`
				} `json:"target"`
			} `json:"ref"`
			PullRequests struct {
				Nodes []struct {
					Number         int       `json:"number"`
					ID             string    `json:"id"`
					Body           string    `json:"body"`
					State          string    `json:"state"`
					IsDraft        bool      `json:"isDraft"`
					Merged         bool      `json:"merged"`
					MergedAt       *string   `json:"mergedAt"`
					HeadRefName    string    `json:"headRefName"`
					HeadRefOID     string    `json:"headRefOid"`
					URL            string    `json:"url"`
					Mergeable      string    `json:"mergeable"`
					MergeStateStat string    `json:"mergeStateStatus"`
					HeadOwner      *gqlActor `json:"headRepositoryOwner"`
					Labels         struct {
						Nodes []Label `json:"nodes"`
					} `json:"labels"`
					Comments gqlComments `json:"comments"`
				} `json:"nodes"`
			} `json:"pullRequests"`
		} `json:"repository"`
	}
	vars := map[string]any{"n": n, "branch": branch, "ref": "refs/heads/" + branch}
	if err := c.query(ctx, observeQuery, vars, &resp); err != nil {
		return Observation{}, err
	}

	var o Observation
	var err error
	g := resp.Repository.Issue
	if o.Issue, err = g.issue(c.Repo); err != nil {
		return o, err
	}
	if o.Blockers, err = c.openBlockers(ctx, g); err != nil {
		return o, err
	}
	if r := resp.Repository.Ref; r != nil {
		o.BranchHead = r.Target.OID
	}

	// headRefName matches a branch of that name in any fork; only this
	// repository's branch is the issue's.
	owner, _, _ := strings.Cut(c.Repo, "/")
	var prs []PR
	comments := map[int]gqlComments{}
	for _, p := range resp.Repository.PullRequests.Nodes {
		if p.HeadOwner == nil || !strings.EqualFold(p.HeadOwner.Login, owner) {
			continue
		}
		pr := PR{
			Number: p.Number, Body: p.Body, NodeID: p.ID, State: "closed", Draft: p.IsDraft, Merged: p.Merged, MergedAt: p.MergedAt,
			HTMLURL: p.URL, Labels: p.Labels.Nodes, MergeableState: strings.ToLower(p.MergeStateStat),
		}
		if p.State == "OPEN" {
			pr.State = "open"
		}
		pr.Head.Ref, pr.Head.SHA = p.HeadRefName, p.HeadRefOID
		switch p.Mergeable { // UNKNOWN until GitHub has computed it, as REST's null
		case "MERGEABLE":
			pr.Mergeable = new(true)
		case "CONFLICTING":
			pr.Mergeable = new(false)
		}
		prs = append(prs, pr)
		comments[p.Number] = p.Comments
	}
	if o.PR = choosePR(prs); o.PR != nil {
		if o.PRComments, err = c.comments(ctx, o.PR.Number, comments[o.PR.Number]); err != nil {
			return o, err
		}
	}
	return o, nil
}
