package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/issues"
)

const (
	actorIDFields  = `... on User { databaseId } ... on Bot { databaseId }`
	actorFields    = `{ __typename ` + actorIDFields + ` }`
	renameFields   = `id createdAt actor ` + actorFields
	timelineFields = `{
	totalCount pageInfo { hasPreviousPage startCursor }
	nodes {
		... on RenamedTitleEvent { ` + renameFields + ` }
		... on LabeledEvent { id createdAt actor ` + actorFields + ` label { name } }
	}
}`
)
const timelineArgs = `itemTypes: [LABELED_EVENT, RENAMED_TITLE_EVENT], last: 100`

const issueFields = `
	number state stateReason title body createdAt updatedAt closedAt lastEditedAt
	issueType { name } milestone { number title }
	author ` + actorFields + ` editor ` + actorFields + `
	includesCreatedEdit
	userContentEdits(first: 2) { totalCount nodes { id editedAt deletedAt editor ` + actorFields + ` } }
	assignees(first: 100) { nodes { databaseId } }
	labels(first: 100) { nodes { name } }
	issueFieldValues(first: 25) {
		nodes {
			__typename
			... on IssueFieldSingleSelectValue {
				name field { ... on IssueFieldSingleSelect { name } }
			}
		}
	}
	blockedBy(first: 100) ` + blockerFields + `
	subIssues(first: 100) ` + blockerFields + `
	parent { number repository { nameWithOwner } }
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

const subIssuesQuery = `query SubIssues($owner: String!, $repo: String!, $number: Int!, $after: String!) {
	repository(owner: $owner, name: $repo) {
		issue(number: $number) { subIssues(first: 100, after: $after) ` + blockerFields + ` }
	}
}`

const dependantsQuery = `query Dependants($owner: String!, $repo: String!, $number: Int!, $after: String) {
 repository(owner: $owner, name: $repo) {
  issue(number: $number) {
   blocking(first: 100, after: $after) {
    pageInfo { hasNextPage endCursor }
    nodes { number state repository { nameWithOwner } }
   }
  }
 }
}`

// OpenDependants reads all live open dependants, including those in other repositories.
func (c *Client) OpenDependants(ctx context.Context, number int) ([]IssueRef, error) {
	type dependant struct {
		graphIssueRef
		State string
	}
	var refs []IssueRef
	var after *string
	cursors := make(map[string]bool)
	for {
		data, err := graphQuery[struct {
			Issue *struct{ Blocking *connection[dependant] }
		}](ctx, c, dependantsQuery, map[string]any{"number": number, "after": after})
		if err != nil {
			return nil, err
		}
		if data.Issue == nil {
			return nil, ErrNotFound
		}
		page := data.Issue.Blocking
		if page == nil {
			return nil, fmt.Errorf("GitHub issue #%d has unreadable dependants", number)
		}
		for _, node := range page.Nodes {
			switch node.State {
			case "OPEN":
				refs = append(refs, node.ref())
			case "CLOSED":
			default:
				return nil, fmt.Errorf("GitHub dependant #%d has unreadable state", node.Number)
			}
		}
		after, err = nextPage(page.PageInfo, cursors)
		if err != nil || after == nil {
			return refs, err
		}
	}
}

const prFields = `
	number baseRefName baseRefOid headRefName headRefOid state merged mergedAt updatedAt title body
	mergeCommit { oid } isCrossRepository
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

const mergedPRsQuery = `query MergedPRs($owner: String!, $repo: String!, $after: String) {
	repository(owner: $owner, name: $repo) {
		pullRequests(first: 50, after: $after, states: [MERGED], orderBy: {field: CREATED_AT, direction: ASC}) {
			pageInfo { hasNextPage endCursor }
			nodes { number baseRefName headRefName merged mergedAt mergeCommit { oid } isCrossRepository }
		}
	}
}`

const branchPRsQuery = `query BranchPRs($owner: String!, $repo: String!, $branch: String!, $after: String) {
	repository(owner: $owner, name: $repo) {
		pullRequests(first: 50, after: $after, headRefName: $branch, states: [OPEN, CLOSED, MERGED]) {
			pageInfo { hasNextPage endCursor }
			nodes { ` + prFields + ` }
		}
	}
}`

// BranchPullRequests reads pull requests in all states from the repository's
// named head branch.
//
// Deliberate duplication: PRForBranch in kindling/internal/github/github.go
// also reads a branch's pull requests, then prefers an open one. Share the
// lookup when both clients can use the same transport and branch scope.
// scanPRs in controlplane/github/pulls.go pages through repository-wide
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
		issueFields(first: 25) {
			nodes {
				__typename
				... on IssueFieldSingleSelect { id fullDatabaseId name options { name } }
			}
		}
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
	repository(owner: $owner, name: $repo) {
		issue(number: $number) {
			` + issueFields + `
			subIssueRemoval: timelineItems(itemTypes: [SUB_ISSUE_REMOVED_EVENT], last: 1) {
				nodes { ... on SubIssueRemovedEvent { id } }
			}
		}
	}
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
		ID        string
		CreatedAt time.Time
		Actor     graphActor
		Label     *graphLabel
	}
)

type graphBodyEdit struct {
	ID                  string
	EditedAt, DeletedAt time.Time
	Editor              graphActor
}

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
	IssueFieldValues                   *connection[graphIssueFieldValue]
	BlockedBy, SubIssues               connection[graphIssueRef]
	Parent                             *graphIssueRef
	TimelineItems, TitleHistory        connection[graphEvent]
	SubIssueRemoval                    connection[graphEvent]
	IncludesCreatedEdit                bool
	UserContentEdits                   *connection[*graphBodyEdit]
}

type graphIssueFieldValue struct {
	Type  string `json:"__typename"`
	Name  string
	Field *struct{ Name string }
}

type graphIssueField struct {
	Type           string `json:"__typename"`
	ID, Name       string
	FullDatabaseID json.Number
	Options        []struct{ Name string }
}

func (f graphIssueField) snapshot() (issues.SingleSelectField, error) {
	field := issues.SingleSelectField{ID: f.ID, Name: f.Name}
	if f.FullDatabaseID != "" {
		id, err := f.FullDatabaseID.Int64()
		if err != nil {
			return issues.SingleSelectField{}, fmt.Errorf("GitHub issue field %q database ID: %w", f.Name, err)
		}
		field.DatabaseID = id
	}
	for _, option := range f.Options {
		field.Options = append(field.Options, option.Name)
	}
	return field, nil
}

func decodeIssueFields(raw json.RawMessage) ([]issues.SingleSelectField, error) {
	var page *connection[graphIssueField]
	if len(raw) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(raw, &page); err != nil || page == nil {
		return nil, err
	}
	fields := make([]issues.SingleSelectField, 0, len(page.Nodes))
	for _, node := range page.Nodes {
		if node.Type != "IssueFieldSingleSelect" {
			continue
		}
		field, err := node.snapshot()
		if err != nil {
			return nil, err
		}
		fields = append(fields, field)
	}
	return fields, nil
}

type graphPR struct {
	Number                         int
	BaseRefName, BaseRefOID        string
	HeadRefName, HeadRefOID, State string
	Title, Body                    string
	Author                         graphActor
	Merged, IsCrossRepository      bool
	MergedAt, UpdatedAt            time.Time
	MergeCommit                    struct{ OID string }
	Labels                         connection[graphLabel]
}

func (p graphPR) snapshot() PR {
	result := PR{
		Number:            p.Number,
		BaseRef:           p.BaseRefName,
		BaseOID:           p.BaseRefOID,
		HeadRef:           p.HeadRefName,
		HeadOID:           p.HeadRefOID,
		State:             p.State,
		Merged:            p.Merged,
		MergedAt:          p.MergedAt,
		UpdatedAt:         p.UpdatedAt,
		MergeOID:          p.MergeCommit.OID,
		IsCrossRepository: p.IsCrossRepository,
		Title:             p.Title,
		Body:              p.Body,
		Author:            p.Author.actor(),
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

// issueRelations includes closed endpoints and follows every page.
func (c *Client) issueRelations(ctx context.Context, number int, page connection[graphIssueRef], query string) ([]IssueRef, error) {
	refs := issueRefs(page.Nodes)
	cursors := make(map[string]bool)
	for page.PageInfo.HasNextPage {
		after, err := nextPage(page.PageInfo, cursors)
		if err != nil {
			return nil, err
		}
		data, err := graphQuery[struct {
			Issue *struct{ BlockedBy, SubIssues connection[graphIssueRef] }
		}](ctx, c, query, map[string]any{"number": number, "after": after})
		if err != nil {
			return nil, err
		}
		if data.Issue == nil {
			return nil, ErrNotFound
		}
		page = data.Issue.BlockedBy
		if query == subIssuesQuery {
			page = data.Issue.SubIssues
		}
		refs = append(refs, issueRefs(page.Nodes)...)
	}
	return refs, nil
}

func (c *Client) issueSnapshot(ctx context.Context, node graphIssue) (Issue, error) {
	if node.IssueFieldValues == nil {
		return Issue{}, fmt.Errorf("GitHub issue #%d has unreadable issue field values", node.Number)
	}
	issue := Issue{
		Number:      node.Number,
		State:       node.State,
		StateReason: node.StateReason,
		Title:       node.Title,
		Body:        node.Body,
		Type:        node.IssueType.Name,
		Milestone:   node.Milestone,
		UpdatedAt:   node.UpdatedAt,
		CreatedAt:   node.CreatedAt,
		ClosedAt:    node.ClosedAt,
		Author:      node.Author.actor(),
		BodyEdit:    Attribution{Actor: node.Editor.actor(), At: node.LastEditedAt, Edited: node.Editor.present() || !node.LastEditedAt.IsZero()},
		Labels:      make(map[string]Attribution, len(node.Labels.Nodes)),
		FieldValues: make(map[string]string),
	}
	issue.BodyHistory = node.bodyHistory(&issue.BodyEdit)
	for _, value := range node.IssueFieldValues.Nodes {
		if value.Type == "IssueFieldSingleSelectValue" && value.Field != nil && value.Field.Name != "" {
			issue.FieldValues[value.Field.Name] = value.Name
		}
	}
	// A page of completed blockers cannot establish readiness while another
	// page remains. The inline page covers issues with at most 100 links.
	if node.Parent != nil {
		issue.Parent = node.Parent.ref()
	}
	var err error
	issue.BlockedBy, err = c.issueRelations(ctx, node.Number, node.BlockedBy, blockersQuery)
	if err != nil {
		return Issue{}, err
	}
	issue.SubIssues, err = c.issueRelations(ctx, node.Number, node.SubIssues, subIssuesQuery)
	if err != nil {
		return Issue{}, err
	}
	if len(node.SubIssueRemoval.Nodes) != 0 {
		issue.LastSubIssueRemoval = node.SubIssueRemoval.Nodes[0].ID
	}
	for _, assignee := range node.Assignees.Nodes {
		issue.Assignees = append(issue.Assignees, assignee.actor())
	}
	// A rename can precede the entire mixed window even when all current
	// labels are found. The alias reads the latest rename in the same request.
	for _, event := range node.TitleHistory.Nodes {
		issue.TitleEdit = Attribution{ID: event.ID, Actor: event.Actor.actor(), At: event.CreatedAt, Edited: true}
	}
	for _, label := range node.Labels.Nodes {
		issue.Labels[label.Name] = Attribution{}
	}

	page := node.TimelineItems
	mayOverflow := page.TotalCount > len(page.Nodes)
	missing := len(issue.Labels)
	found := make(map[string]bool, missing)
	for {
		// GitHub lists timeline nodes oldest first. The newest match wins
		// even when its actor is null or two events have the same timestamp.
		for i := len(page.Nodes) - 1; i >= 0; i-- {
			event := page.Nodes[i]
			if event.Label == nil {
				continue
			}
			if _, current := issue.Labels[event.Label.Name]; current && !found[event.Label.Name] {
				found[event.Label.Name] = true
				issue.Labels[event.Label.Name] = Attribution{ID: event.ID, Actor: event.Actor.actor(), At: event.CreatedAt}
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

// bodyHistory reads the newest end of the edit list, which GitHub returns
// newest first without documenting the order. A first entry that does not match
// the body's last editor and time leaves the history unknown.
// Even an unusable page can show that an edit occurred. The writer and time
// remain unknown when the issue fields omit them.
func (node graphIssue) bodyHistory(body *Attribution) *BodyHistory {
	page := node.UserContentEdits
	if page == nil {
		return nil
	}
	count := page.TotalCount
	observedCount := max(count, len(page.Nodes))
	if node.IncludesCreatedEdit {
		count--
		observedCount--
	}
	if observedCount > 0 {
		body.Edited = true
	}
	if len(page.Nodes) != min(page.TotalCount, 2) {
		return nil
	}
	if count == 0 && !body.Edited {
		return &BodyHistory{}
	}
	if count < 1 || !body.Edited || body.At.IsZero() {
		return nil
	}
	latest := page.Nodes[0]
	if latest == nil || latest.ID == "" || !latest.DeletedAt.IsZero() || !latest.EditedAt.Equal(body.At) || latest.Editor.actor() != body.Actor {
		return nil
	}
	history := &BodyHistory{Count: count}
	if count > 1 {
		previous := page.Nodes[1]
		if previous == nil || previous.ID == "" || previous.ID == latest.ID ||
			!previous.DeletedAt.IsZero() || previous.EditedAt.IsZero() || previous.EditedAt.After(latest.EditedAt) {
			return nil
		}
		history.PreviousID = previous.ID
	}
	body.ID = latest.ID
	return history
}

type graphFailure struct {
	Type, Message string
	Path          []any
}

// An explicit access denial leaves the independent author and label fields
// readable. Surface resolver failures so a reconcile retries the observation
// before granting triage or judging a pending rewrite.
func optionalIssueEditHistory(failure graphFailure) bool {
	path := failure.Path
	return failure.Type == "FORBIDDEN" && len(path) > 0 && path[len(path)-1] == "userContentEdits"
}

// graphPost sends one GraphQL request and returns its data object. The
// repository's owner and name are always supplied as variables. A caller can
// accept errors on optional selections by handling their response paths.
func graphPost(ctx context.Context, c *Client, query string, variables map[string]any, handlePathError ...func(graphFailure) bool) (json.RawMessage, error) {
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
		Errors []graphFailure
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return nil, err
	}
	for _, failure := range result.Errors {
		if failure.Type == "RATE_LIMITED" {
			return nil, c.auth.limit(response.Header)
		}
	}
	for _, failure := range result.Errors {
		if slices.ContainsFunc(handlePathError, func(handle func(graphFailure) bool) bool { return handle(failure) }) {
			continue
		}
		if failure.Type == "NOT_FOUND" {
			return nil, ErrNotFound
		}
		if failure.Type == "FORBIDDEN" {
			return nil, &StatusError{Status: http.StatusForbidden, Message: failure.Message}
		}
		return nil, fmt.Errorf("GitHub GraphQL: %s", failure.Message)
	}
	return result.Data, nil
}

func graphQuery[T any](ctx context.Context, c *Client, query string, variables map[string]any, handlePathError ...func(graphFailure) bool) (T, error) {
	var zero T
	data, err := graphPost(ctx, c, query, variables, handlePathError...)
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
