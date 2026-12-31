// Package issuegraph collects issue graph facts using the caller's GitHub sign-in.
package issuegraph

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"

	"github.com/katl-dev/orchestrator/internal/githubrepo"
	"github.com/katl-dev/orchestrator/issues"
)

// Read collects the facts needed by issues.EvaluateGraph. A failure returns no
// snapshot. The caller captures at before the read so activity counts can be
// rewound to that time.
//
// Snapshot collection follows katl-dev/katl cmd/katl-queue/parentsquery.go.
func Read(ctx context.Context, repository string, at time.Time, labels issues.Labels, transport http.RoundTripper) (issues.GraphSnapshot, error) {
	owner, name, ok := githubrepo.Split(repository)
	if !ok {
		return issues.GraphSnapshot{}, fmt.Errorf("GitHub repository %q must be in owner/name form", repository)
	}
	client, err := api.NewGraphQLClient(api.ClientOptions{
		Host:         githubrepo.Host,
		Timeout:      30 * time.Second,
		LogIgnoreEnv: true,
		Transport:    transport,
	})
	if err != nil {
		return issues.GraphSnapshot{}, fmt.Errorf("create GitHub client (run gh auth login): %w", err)
	}

	snapshot := issues.GraphSnapshot{At: at}
	nodes, err := readPages(nil, func(after *string) (connection[issueNode], error) {
		var data struct {
			Repository *struct {
				NameWithOwner string
				Issues        connection[issueNode]
			}
		}
		if err := query(ctx, client, graphIssuesQuery, map[string]any{"owner": owner, "name": name, "after": after}, &data); err != nil {
			return connection[issueNode]{}, err
		}
		if data.Repository == nil || data.Repository.NameWithOwner == "" {
			return connection[issueNode]{}, errors.New("GitHub returned no repository identity")
		}
		snapshot.Repository = data.Repository.NameWithOwner
		return data.Repository.Issues, nil
	})
	if err != nil {
		return issues.GraphSnapshot{}, fmt.Errorf("list issues in %s: %w", repository, err)
	}
	for _, node := range nodes {
		issue, err := readIssue(ctx, client, snapshot.Repository, node)
		if err != nil {
			return issues.GraphSnapshot{}, fmt.Errorf("read %s#%d: %w", snapshot.Repository, node.Number, err)
		}
		snapshot.Issues = append(snapshot.Issues, issue)
	}

	snapshot.References = issues.GraphReferences(snapshot, labels)
	for refs := snapshot.References; len(refs) > 0; {
		repo := refs[0].Repository
		n := 1
		for n < len(refs) && n < 100 && refs[n].Repository == repo {
			n++
		}
		if err := resolveReferences(ctx, client, repo, refs[:n]); err != nil {
			return issues.GraphSnapshot{}, fmt.Errorf("resolve Closes when references in %s: %w", repo, err)
		}
		refs = refs[n:]
	}
	return snapshot, nil
}

type stateEvent struct {
	Type      string `json:"__typename"`
	CreatedAt time.Time
}

type blocker struct {
	Number     int
	Repository struct{ NameWithOwner string }
}

type issueNode struct {
	Number           int
	Title            string
	Body             string
	State            string
	CreatedAt        time.Time
	IssueType        struct{ Name string }
	Labels           connection[struct{ Name string }]
	Milestone        struct{ Title string }
	SubIssuesSummary struct{ Total int }
	TimelineItems    connection[stateEvent]
	BlockedBy        connection[blocker]
}

type subIssue struct {
	State         string
	CreatedAt     time.Time
	TimelineItems connection[stateEvent]
}

func readIssue(ctx context.Context, client *api.GraphQLClient, repository string, node issueNode) (issues.GraphIssue, error) {
	issue := issues.GraphIssue{
		Number:    node.Number,
		Title:     node.Title,
		Body:      node.Body,
		Closed:    node.State == "CLOSED",
		Type:      node.IssueType.Name,
		Milestone: node.Milestone.Title,
		CreatedAt: node.CreatedAt,
	}
	for _, label := range node.Labels.Nodes {
		issue.Labels = append(issue.Labels, label.Name)
	}
	events, err := readIssuePages(ctx, client, eventsQuery, repository, node.Number, &node.TimelineItems)
	if err != nil {
		return issues.GraphIssue{}, fmt.Errorf("read state changes: %w", err)
	}
	for _, event := range events {
		issue.Events = append(issue.Events, issues.GraphStateEvent{At: event.CreatedAt, Closed: event.Type == "ClosedEvent"})
	}
	blockers, err := readIssuePages(ctx, client, graphBlockersQuery, repository, node.Number, &node.BlockedBy)
	if err != nil {
		return issues.GraphIssue{}, fmt.Errorf("read blockers: %w", err)
	}
	for _, blocker := range blockers {
		if strings.EqualFold(blocker.Repository.NameWithOwner, repository) {
			issue.Blockers = append(issue.Blockers, blocker.Number)
		}
	}
	if !issue.Closed && node.SubIssuesSummary.Total > 0 {
		children, err := readIssuePages[subIssue](ctx, client, subIssuesQuery, repository, node.Number, nil)
		if err != nil {
			return issues.GraphIssue{}, fmt.Errorf("read sub-issues: %w", err)
		}
		for _, child := range children {
			changedAt := child.CreatedAt
			if events := child.TimelineItems.Nodes; len(events) > 0 {
				changedAt = events[0].CreatedAt // GitHub returns only the last state change.
			}
			issue.SubIssues = append(issue.SubIssues, issues.GraphSubIssue{Closed: child.State == "CLOSED", ChangedAt: changedAt})
		}
	}
	return issue, nil
}

type connection[T any] struct {
	Nodes    []T
	PageInfo struct {
		HasNextPage bool
		EndCursor   string
	}
}

// Deliberate duplication: nextPage in controlplane/github/comments.go also
// rejects missing and repeated cursors. Sharing here would couple the CLI to
// the App client. A third user outside that package would justify joining them.
func readPages[T any](first *connection[T], load func(*string) (connection[T], error)) ([]T, error) {
	var nodes []T
	var after *string
	seen := map[string]bool{}
	for {
		var page connection[T]
		if first != nil {
			page, first = *first, nil
		} else {
			var err error
			page, err = load(after)
			if err != nil {
				return nil, err
			}
		}
		nodes = append(nodes, page.Nodes...)
		if !page.PageInfo.HasNextPage {
			return nodes, nil
		}
		cursor := page.PageInfo.EndCursor
		if cursor == "" || seen[cursor] {
			return nil, errors.New("GitHub pagination cursor did not advance")
		}
		seen[cursor] = true
		after = &cursor
	}
}

func readIssuePages[T any](ctx context.Context, client *api.GraphQLClient, operation, repository string, number int, first *connection[T]) ([]T, error) {
	owner, name, _ := strings.Cut(repository, "/")
	return readPages(first, func(after *string) (connection[T], error) {
		var data struct {
			Repository *struct {
				Issue *struct{ Page connection[T] }
			}
		}
		vars := map[string]any{"owner": owner, "name": name, "number": number, "after": after}
		if err := query(ctx, client, operation, vars, &data); err != nil {
			return connection[T]{}, err
		}
		if data.Repository == nil || data.Repository.Issue == nil {
			return connection[T]{}, errors.New("GitHub returned no issue")
		}
		return data.Repository.Issue.Page, nil
	})
}
