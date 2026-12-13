package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

const (
	actorIDFields  = `... on User { databaseId } ... on Bot { databaseId }`
	actorFields    = `{ __typename ` + actorIDFields + ` }`
	renameFields   = `createdAt actor ` + actorFields
	timelineFields = `{
	totalCount pageInfo { hasPreviousPage startCursor }
	nodes {
		... on RenamedTitleEvent { ` + renameFields + ` }
		... on LabeledEvent { createdAt actor ` + actorFields + ` label { name } }
	}
}`
)
const timelineArgs = `itemTypes: [LABELED_EVENT, RENAMED_TITLE_EVENT], last: 100`

const issueFields = `
	number state stateReason title body createdAt updatedAt closedAt lastEditedAt
	issueType { name } milestone { number title }
	author ` + actorFields + ` editor ` + actorFields + `
	assignees(first: 100) { nodes { databaseId } }
	labels(first: 100) { nodes { name } }
	blockedBy(first: 100) ` + blockerFields + `
	subIssues(first: 100) { nodes { number repository { nameWithOwner } } }
	timelineItems(` + timelineArgs + `) ` + timelineFields + `
	titleHistory: timelineItems(itemTypes: [RENAMED_TITLE_EVENT], last: 1) {
		nodes { ... on RenamedTitleEvent { ` + renameFields + ` } }
	}
`

const blockerFields = `{
	pageInfo { hasNextPage endCursor }
	nodes { number repository { nameWithOwner } }
}`

const blockersQuery = `query Blockers($owner: String!, $repo: String!, $number: Int!, $after: String!) {
	repository(owner: $owner, name: $repo) {
		issue(number: $number) { blockedBy(first: 100, after: $after) ` + blockerFields + ` }
	}
}`

const prFields = `
	number baseRefName headRefName headRefOid state merged mergedAt updatedAt title body
	author ` + actorFields + `
	labels(first: 100) { nodes { name } }
`

const issuesQuery = `query Issues($owner: String!, $repo: String!, $after: String, $states: [IssueState!]!) {
	repository(owner: $owner, name: $repo) {
		issues(first: 50, after: $after, states: $states, orderBy: {field: UPDATED_AT, direction: DESC}) {
			pageInfo { hasNextPage endCursor }
			nodes { ` + issueFields + ` }
		}
	}
}`

const prsQuery = `query PRs($owner: String!, $repo: String!, $after: String, $states: [PullRequestState!]!) {
	repository(owner: $owner, name: $repo) {
		pullRequests(first: 50, after: $after, states: $states, orderBy: {field: UPDATED_AT, direction: DESC}) {
			pageInfo { hasNextPage endCursor }
			nodes { ` + prFields + ` }
		}
	}
}`

const branchPRsQuery = `query BranchPRs($owner: String!, $repo: String!, $branch: String!, $after: String) {
	repository(owner: $owner, name: $repo) {
		pullRequests(first: 50, after: $after, headRefName: $branch, states: [OPEN, CLOSED, MERGED]) {
			pageInfo { hasNextPage endCursor }
			nodes { isCrossRepository ` + prFields + ` }
		}
	}
}`

// BranchPullRequests reads pull requests in all states from the repository's
// named head branch.
//
// Deliberate duplication: PRForBranch in kindling/internal/github/github.go
// also reads a branch's pull requests, then prefers an open one. Share the
// lookup when both clients can use the same transport and branch scope.
// Cache.resync in controlplane/github/cache.go pages through repository-wide
// pull requests. Share that traversal if another reader needs both an exhaustive
// branch lookup and a scan bounded by an update watermark.
func (c *Client) BranchPullRequests(ctx context.Context, branch string) ([]PR, error) {
	var prs []PR
	var after *string
	cursors := make(map[string]bool)
	for {
		data, err := graphQuery[struct{ PullRequests connection[graphPR] }](ctx, c, branchPRsQuery,
			map[string]any{"branch": branch, "after": after})
		if err != nil {
			return nil, err
		}
		for _, node := range data.PullRequests.Nodes {
			if !node.IsCrossRepository {
				prs = append(prs, node.snapshot())
			}
		}
		after, err = nextPage(data.PullRequests.PageInfo, cursors)
		if err != nil {
			return nil, err
		}
		if after == nil {
			return prs, nil
		}
	}
}

const targetConfigQuery = `query TargetConfig($owner: String!, $repo: String!, $path: String!) {
	repository(owner: $owner, name: $repo) {
		defaultBranchRef {
			target {
				oid
				... on Commit {
					file(path: $path) { object { ... on Blob { text isBinary isTruncated } } }
				}
			}
		}
	}
}`

const issueQuery = `query Issue($owner: String!, $repo: String!, $number: Int!) {
	repository(owner: $owner, name: $repo) { issue(number: $number) { ` + issueFields + ` } }
}`

const prQuery = `query PR($owner: String!, $repo: String!, $number: Int!) {
	repository(owner: $owner, name: $repo) { pullRequest(number: $number) { ` + prFields + ` } }
}`

const timelineQuery = `query History($owner: String!, $repo: String!, $number: Int!, $before: String!) {
	repository(owner: $owner, name: $repo) {
		issue(number: $number) { timelineItems(before: $before, ` + timelineArgs + `) ` + timelineFields + ` }
	}
}`

type pageInfo struct {
	HasNextPage, HasPreviousPage bool
	StartCursor, EndCursor       string
}

type connection[T any] struct {
	Nodes      []T
	PageInfo   pageInfo
	TotalCount int
}

type graphActor struct {
	Type       string `json:"__typename"`
	DatabaseID int64
}

// present reports whether GitHub named an account at all, which is so even
// when it gave the account no database ID.
func (a graphActor) present() bool { return a.Type != "" }

func (a graphActor) actor() Actor {
	return Actor{ID: a.DatabaseID, Bot: a.Type == "Bot"}
}

type (
	graphLabel struct{ Name string }
	graphEvent struct {
		CreatedAt time.Time
		Actor     graphActor
		Label     *graphLabel
	}
)

type graphIssueRef struct {
	Number     int
	Repository struct{ NameWithOwner string }
}

func (r graphIssueRef) ref() IssueRef {
	return IssueRef{Number: r.Number, Repository: r.Repository.NameWithOwner}
}

type graphIssue struct {
	Number                             int
	State, StateReason, Title, Body    string
	CreatedAt, UpdatedAt, LastEditedAt time.Time
	ClosedAt                           time.Time
	Author, Editor                     graphActor
	IssueType                          struct{ Name string }
	Milestone                          Milestone
	Assignees                          connection[graphActor]
	Labels                             connection[graphLabel]
	BlockedBy, SubIssues               connection[graphIssueRef]
	TimelineItems, TitleHistory        connection[graphEvent]
}

type graphPR struct {
	Number                         int
	BaseRefName                    string
	HeadRefName, HeadRefOID, State string
	Title, Body                    string
	Author                         graphActor
	Merged, IsCrossRepository      bool
	MergedAt, UpdatedAt            time.Time
	Labels                         connection[graphLabel]
}

func (p graphPR) snapshot() PR {
	result := PR{
		Number: p.Number, BaseRef: p.BaseRefName, HeadRef: p.HeadRefName, HeadOID: p.HeadRefOID,
		State: p.State, Merged: p.Merged, MergedAt: p.MergedAt, UpdatedAt: p.UpdatedAt,
		Title: p.Title, Body: p.Body, Author: p.Author.actor(),
	}
	for _, label := range p.Labels.Nodes {
		result.Labels = append(result.Labels, label.Name)
	}
	return result
}

func issueRefs(items []graphIssueRef) []IssueRef {
	var refs []IssueRef
	for _, item := range items {
		refs = append(refs, item.ref())
	}
	return refs
}

func (c *Client) issueSnapshot(ctx context.Context, node graphIssue) (Issue, error) {
	issue := Issue{
		Number: node.Number, State: node.State, StateReason: node.StateReason,
		Title: node.Title, Body: node.Body, Type: node.IssueType.Name,
		Milestone: node.Milestone, UpdatedAt: node.UpdatedAt, CreatedAt: node.CreatedAt, ClosedAt: node.ClosedAt, Author: node.Author.actor(),
		BodyEdit:  Attribution{Actor: node.Editor.actor(), At: node.LastEditedAt, Edited: node.Editor.present() || !node.LastEditedAt.IsZero()},
		BlockedBy: issueRefs(node.BlockedBy.Nodes), SubIssues: issueRefs(node.SubIssues.Nodes),
		Labels: make(map[string]Attribution, len(node.Labels.Nodes)),
	}
	// A page of completed blockers cannot establish readiness while another
	// page remains. The inline page covers issues with at most 100 links.
	if node.BlockedBy.PageInfo.HasNextPage {
		cursors := make(map[string]bool)
		page := node.BlockedBy
		for {
			after, err := nextPage(page.PageInfo, cursors)
			if err != nil {
				return Issue{}, err
			}
			if after == nil {
				break
			}
			data, err := graphQuery[struct {
				Issue *struct{ BlockedBy connection[graphIssueRef] }
			}](ctx, c, blockersQuery, map[string]any{"number": node.Number, "after": after})
			if err != nil {
				return Issue{}, err
			}
			if data.Issue == nil {
				return Issue{}, ErrNotFound
			}
			page = data.Issue.BlockedBy
			issue.BlockedBy = append(issue.BlockedBy, issueRefs(page.Nodes)...)
		}
	}
	for _, assignee := range node.Assignees.Nodes {
		issue.Assignees = append(issue.Assignees, assignee.actor())
	}
	// A rename can precede the entire mixed window even when all current
	// labels are found. The alias reads the latest rename in the same request.
	for _, event := range node.TitleHistory.Nodes {
		issue.TitleEdit = Attribution{Actor: event.Actor.actor(), At: event.CreatedAt, Edited: true}
	}
	for _, label := range node.Labels.Nodes {
		issue.Labels[label.Name] = Attribution{}
	}

	page := node.TimelineItems
	mayOverflow := page.TotalCount > len(page.Nodes)
	missing := len(issue.Labels)
	for {
		// GitHub lists timeline nodes oldest first. The newest match wins
		// even when its actor is null or two events have the same timestamp.
		for i := len(page.Nodes) - 1; i >= 0; i-- {
			event := page.Nodes[i]
			if event.Label == nil {
				continue
			}
			if attribution, current := issue.Labels[event.Label.Name]; current && attribution.At.IsZero() {
				issue.Labels[event.Label.Name] = Attribution{Actor: event.Actor.actor(), At: event.CreatedAt}
				missing--
			}
		}
		if missing == 0 || !mayOverflow || !page.PageInfo.HasPreviousPage {
			return issue, nil
		}
		cursor := page.PageInfo.StartCursor
		if cursor == "" {
			return Issue{}, errors.New("GitHub history page has no cursor")
		}
		data, err := graphQuery[struct {
			Issue *struct{ TimelineItems connection[graphEvent] }
		}](ctx, c, timelineQuery, map[string]any{"number": node.Number, "before": cursor})
		if err != nil {
			return Issue{}, err
		}
		if data.Issue == nil {
			return Issue{}, ErrNotFound
		}
		page = data.Issue.TimelineItems
		if page.PageInfo.HasPreviousPage && page.PageInfo.StartCursor == cursor {
			return Issue{}, errors.New("GitHub history cursor did not advance")
		}
	}
}

// graphPost sends one GraphQL request and returns its data object. The
// repository's owner and name are always supplied as variables.
func graphPost(ctx context.Context, c *Client, query string, variables map[string]any) (json.RawMessage, error) {
	variables["owner"], variables["repo"] = c.owner, c.repo
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/graphql", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if err := c.auth.responseError(response); err != nil {
		return nil, err
	}
	var result struct {
		Data   json.RawMessage
		Errors []struct{ Type, Message string }
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return nil, err
	}
	for _, failure := range result.Errors {
		if failure.Type == "RATE_LIMITED" {
			return nil, c.auth.limit(response.Header)
		}
	}
	if len(result.Errors) != 0 {
		if result.Errors[0].Type == "NOT_FOUND" {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("GitHub GraphQL: %s", result.Errors[0].Message)
	}
	return result.Data, nil
}

func graphQuery[T any](ctx context.Context, c *Client, query string, variables map[string]any) (T, error) {
	var zero T
	data, err := graphPost(ctx, c, query, variables)
	if err != nil {
		return zero, err
	}
	var result struct{ Repository *T }
	if err := json.Unmarshal(data, &result); err != nil {
		return zero, err
	}
	if result.Repository == nil {
		return zero, ErrNotFound
	}
	return *result.Repository, nil
}
