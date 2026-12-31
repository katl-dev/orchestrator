package github

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
)

// The GraphQL reads below fetch in one request what the REST endpoints take
// one request each for. They return the same types, with GraphQL's values
// mapped to what the REST API says, so callers cannot tell the two apart.
//
// Each connection is read to a fixed size. A connection that does not fit is
// read again over REST rather than truncated, except for labels and field
// values, for which a page covers ordinary use.

const (
	issueFields = `fullDatabaseId number updatedAt title milestone { number } state stateReason issueType { name } subIssuesSummary { total } parent { number repository { nameWithOwner } } author { __typename login } labels(first: 50) { nodes { name } } issueDependenciesSummary { blockedBy }
    issueFieldValues(first: 50) { nodes { ... on IssueFieldSingleSelectValue {
      name field { ... on IssueFieldSingleSelect { fullDatabaseId name } }
    } } }`
	blockerFields = `blockedBy(first: 50) { pageInfo { hasNextPage } nodes { ` + issueFields + ` } }`
	// The poll reads a blocker's identity and state only. Its full fields would
	// be charged once per possible blocker of every listed issue, about 50
	// points a page instead of 2, and an open blocker here is listed anyway.
	blockerRefFields = `blockedBy(first: 50) { pageInfo { hasNextPage } nodes { fullDatabaseId number state repository { nameWithOwner } } }`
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
	FullDatabaseID string     `json:"fullDatabaseId"`
	Number         int        `json:"number"`
	Title          string     `json:"title"`
	Body           string     `json:"body"`
	Milestone      *Milestone `json:"milestone"`
	State          string     `json:"state"`
	StateReason    string     `json:"stateReason"`
	UpdatedAt      time.Time  `json:"updatedAt"`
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
	FieldValues struct {
		Nodes []struct {
			Name  string        `json:"name"`
			Field gqlIssueField `json:"field"`
		} `json:"nodes"`
	} `json:"issueFieldValues"`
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
		ID:           id,
		Number:       g.Number,
		Title:        g.Title,
		Body:         g.Body,
		Milestone:    g.Milestone,
		State:        strings.ToLower(g.State),
		StateReason:  strings.ToLower(g.StateReason),
		UpdatedAt:    g.UpdatedAt,
		User:         g.Author.user(),
		Labels:       g.Labels.Nodes,
		Dependencies: Dependencies{BlockedBy: g.Dependencies.BlockedBy},
		SubIssues:    SubIssuesSummary{Total: g.SubIssues.Total},
		Type:         g.Type,
	}
	if g.Parent != nil && strings.EqualFold(g.Parent.Repository.NameWithOwner, repo) {
		i.Parent = g.Parent.Number
	}
	for _, v := range g.FieldValues.Nodes {
		if v.Field.FullDatabaseID == "" {
			continue
		}
		id, err := v.Field.restID()
		if err != nil {
			return Issue{}, fmt.Errorf("issue %d: %w", g.Number, err)
		}
		i.FieldValues = append(i.FieldValues, IssueFieldValue{
			FieldID:   id,
			FieldName: v.Field.Name,
			Option:    &SingleSelectOption{Name: v.Name},
		})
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

func (c *Client) query(ctx context.Context, query string, vars map[string]any, response any) error {
	return c.queryRepo(ctx, c.Repo, query, vars, response)
}

func (c *Client) queryRepo(ctx context.Context, repo, query string, vars map[string]any, response any) error {
	owner, name, _ := strings.Cut(repo, "/")
	vars["owner"], vars["name"] = owner, name
	if err := c.graphQL.DoWithContext(ctx, query, vars, response); err != nil {
		// go-gh has decoded data already. When field values alone are
		// forbidden, keep the issue data so scheduling can use labels.
		if onlyFieldValuesForbidden(err) {
			return nil
		}
		return fmt.Errorf("graphql: %w", err)
	}
	return nil
}

func onlyFieldValuesForbidden(err error) bool {
	var gqlErr *api.GraphQLError
	if !errors.As(err, &gqlErr) || len(gqlErr.Errors) == 0 {
		return false
	}
	for _, item := range gqlErr.Errors {
		if item.Type != "FORBIDDEN" || !slices.Contains(item.Path, "issueFieldValues") {
			return false
		}
	}
	return true
}

type gqlIssueField struct {
	Type           string               `json:"__typename"`
	FullDatabaseID string               `json:"fullDatabaseId"`
	Name           string               `json:"name"`
	Options        []SingleSelectOption `json:"options"`
}

func (f gqlIssueField) restID() (int64, error) {
	id, err := strconv.ParseInt(f.FullDatabaseID, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("issue field %q id %q: %w", f.Name, f.FullDatabaseID, err)
	}
	return id, nil
}

func (c *Client) issueFields(ctx context.Context, repo string) ([]gqlIssueField, error) {
	const query = `query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    issueFields(first: 50) { nodes {
      __typename
      ... on IssueFieldSingleSelect { fullDatabaseId name options { name } }
      ... on IssueFieldText { fullDatabaseId name }
    } }
  }
}`
	var resp struct {
		Repository struct {
			IssueFields struct {
				Nodes []gqlIssueField `json:"nodes"`
			} `json:"issueFields"`
		} `json:"repository"`
	}
	if err := c.queryRepo(ctx, repo, query, map[string]any{}, &resp); err != nil {
		return nil, err
	}
	return resp.Repository.IssueFields.Nodes, nil
}

// nameFields fills names omitted by REST for fields the repository lists.
func (c *Client) nameFields(ctx context.Context, repo string, issues []Issue) {
	var unnamed []*IssueFieldValue
	for _, issue := range issues {
		for j := range issue.FieldValues {
			value := &issue.FieldValues[j]
			if value.FieldID != 0 && value.FieldName == "" {
				unnamed = append(unnamed, value)
			}
		}
	}
	if len(unnamed) == 0 {
		return
	}
	fields, err := c.issueFields(ctx, repo)
	if err != nil {
		c.log.Warn("could not resolve issue field names", "repository", repo, "err", err)
		return
	}
	names := make(map[string]string, len(fields))
	for _, field := range fields {
		names[field.FullDatabaseID] = field.Name
	}
	for _, value := range unnamed {
		value.FieldName = names[strconv.FormatInt(value.FieldID, 10)]
	}
}

// SingleSelectFieldID returns the REST ID of a repository field offering option.
func (c *Client) SingleSelectFieldID(ctx context.Context, name, option string) (int64, error) {
	fields, err := c.issueFields(ctx, c.Repo)
	if err != nil {
		return 0, err
	}
	for _, field := range fields {
		if field.Type != "IssueFieldSingleSelect" || field.Name != name {
			continue
		}
		if !slices.Contains(field.Options, SingleSelectOption{Name: option}) {
			return 0, fmt.Errorf("issue field %q has no option %q", name, option)
		}
		return field.restID()
	}
	return 0, fmt.Errorf("single-select issue field %q not found", name)
}

// TextFieldID returns the REST ID of the named text field.
func (c *Client) TextFieldID(ctx context.Context, name string) (int64, error) {
	fields, err := c.issueFields(ctx, c.Repo)
	if err != nil {
		return 0, err
	}
	for _, field := range fields {
		if field.Type == "IssueFieldText" && field.Name == name {
			return field.restID()
		}
	}
	return 0, fmt.Errorf("text issue field %q not found", name)
}

type MergeQueueState struct {
	On       bool
	Queued   bool
	Added    time.Time // newest AddedToMergeQueueEvent, zero if none
	HeadOID  string
	HeadDate time.Time // committer date of the PR's last commit
}

// EntryTested reports whether the latest queue entry tested head. Kindling
// guards enqueue with expectedHeadOid and commits just before pushing. A
// push removes the PR from the queue, so an enqueue before the commit belongs
// to an earlier head. A hand-made commit with an old committer date can make
// an earlier entry look current and cost one fix attempt or re-add.
func (s MergeQueueState) EntryTested(head string) bool {
	return !s.Added.IsZero() && s.HeadOID == head && !s.Added.Before(s.HeadDate)
}

// MergeQueue reads the branch's queue and the PR's latest entry and head.
func (c *Client) MergeQueue(ctx context.Context, branch string, n int) (MergeQueueState, error) {
	const query = `query($owner: String!, $name: String!, $branch: String!, $pr: Int!) {
  repository(owner: $owner, name: $name) {
    mergeQueue(branch: $branch) { id }
    pullRequest(number: $pr) {
      isInMergeQueue
      commits(last: 1) { nodes { commit { oid committedDate } } }
      timelineItems(last: 1, itemTypes: [ADDED_TO_MERGE_QUEUE_EVENT]) {
        nodes { ... on AddedToMergeQueueEvent { createdAt } }
      }
    }
  }
}`
	var resp struct {
		Repository struct {
			MergeQueue *struct {
				ID string `json:"id"`
			} `json:"mergeQueue"`
			PullRequest struct {
				IsInMergeQueue bool `json:"isInMergeQueue"`
				Commits        struct {
					Nodes []struct {
						Commit struct {
							OID           string    `json:"oid"`
							CommittedDate time.Time `json:"committedDate"`
						} `json:"commit"`
					} `json:"nodes"`
				} `json:"commits"`
				TimelineItems struct {
					Nodes []struct {
						CreatedAt time.Time `json:"createdAt"`
					} `json:"nodes"`
				} `json:"timelineItems"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := c.query(ctx, query, map[string]any{"branch": branch, "pr": n}, &resp); err != nil {
		return MergeQueueState{}, err
	}
	pr := resp.Repository.PullRequest
	state := MergeQueueState{On: resp.Repository.MergeQueue != nil, Queued: pr.IsInMergeQueue}
	if len(pr.Commits.Nodes) > 0 {
		commit := pr.Commits.Nodes[0].Commit
		state.HeadOID, state.HeadDate = commit.OID, commit.CommittedDate
	}
	if len(pr.TimelineItems.Nodes) > 0 {
		state.Added = pr.TimelineItems.Nodes[0].CreatedAt
	}
	return state, nil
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
