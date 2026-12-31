package issuegraph

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"

	"github.com/katl-dev/orchestrator/issues"
)

const (
	pageInfo    = `pageInfo { hasNextPage endCursor }`
	stateEvents = `itemTypes: [CLOSED_EVENT, REOPENED_EVENT]`
	stateNodes  = `nodes { __typename ... on ClosedEvent { createdAt } ... on ReopenedEvent { createdAt } }`
	blockers    = `{
		` + pageInfo + `
		nodes { number repository { nameWithOwner } }
	}`
)

const graphIssuesQuery = `query GraphIssues($owner: String!, $name: String!, $after: String) {
	repository(owner: $owner, name: $name) {
		nameWithOwner
		issues(first: 100, after: $after, states: [OPEN, CLOSED]) {
			` + pageInfo + `
			nodes {
				number title body state createdAt issueType { name } milestone { title }
				labels(first: 100) { nodes { name } }
				subIssuesSummary { total }
				timelineItems(first: 10, ` + stateEvents + `) { ` + pageInfo + ` ` + stateNodes + ` }
				blockedBy(first: 100) ` + blockers + `
			}
		}
	}
}`

const eventsQuery = `query GraphEvents($owner: String!, $name: String!, $number: Int!, $after: String) {
	repository(owner: $owner, name: $name) {
		issue(number: $number) {
			page: timelineItems(first: 100, after: $after, ` + stateEvents + `) { ` + pageInfo + ` ` + stateNodes + ` }
		}
	}
}`

const graphBlockersQuery = `query GraphBlockers($owner: String!, $name: String!, $number: Int!, $after: String) {
	repository(owner: $owner, name: $name) {
		issue(number: $number) { page: blockedBy(first: 100, after: $after) ` + blockers + ` }
	}
}`

const subIssuesQuery = `query GraphSubIssues($owner: String!, $name: String!, $number: Int!, $after: String) {
	repository(owner: $owner, name: $name) {
		issue(number: $number) {
			page: subIssues(first: 100, after: $after) {
				` + pageInfo + `
				nodes { state createdAt timelineItems(last: 1, ` + stateEvents + `) { ` + stateNodes + ` } }
			}
		}
	}
}`

// resolveReferences batches issueOrPullRequest lookups as in katl-dev/katl
// cmd/katl-queue/world.go (references and decodeReferences).
func resolveReferences(ctx context.Context, client *api.GraphQLClient, repo string, refs []issues.GraphReference) error {
	owner, name, _ := strings.Cut(repo, "/")
	vars := map[string]any{"owner": owner, "name": name}
	var declarations, selections strings.Builder
	for _, ref := range refs {
		// GraphQL Int is signed 32-bit. These numbers cannot name an issue
		// or pull request, so they stay unresolved.
		if ref.Number > math.MaxInt32 {
			continue
		}
		alias := "n" + strconv.Itoa(ref.Number)
		vars[alias] = ref.Number
		fmt.Fprintf(&declarations, ", $%s: Int!", alias)
		// Distinct aliases keep the issue and pull request state enums separate.
		fmt.Fprintf(&selections, `%s: issueOrPullRequest(number: $%s) {
			... on Issue { issueState: state }
			... on PullRequest { pullState: state }
		}`, alias, alias)
	}
	if selections.Len() == 0 {
		return nil
	}
	operation := `query GraphReferences($owner: String!, $name: String!` + declarations.String() + `) {
		repository(owner: $owner, name: $name) { ` + selections.String() + ` }
	}`
	var data struct {
		Repository map[string]*struct{ IssueState, PullState string }
	}
	if err := query(ctx, client, operation, vars, &data); err != nil && !onlyNotFound(err) {
		return err
	}
	for i := range refs {
		if item := data.Repository["n"+strconv.Itoa(refs[i].Number)]; item != nil {
			refs[i].Resolved = item.IssueState == "CLOSED" || item.PullState == "MERGED"
		}
	}
	return nil
}

func onlyNotFound(err error) bool {
	var graphqlErr *api.GraphQLError
	if !errors.As(err, &graphqlErr) {
		return false
	}
	for _, item := range graphqlErr.Errors {
		if item.Type != "NOT_FOUND" {
			return false
		}
	}
	return true
}

// Deliberate duplication: pushBackoff in controlplane/branches.go and the
// loops in controlplane/budget/budget.go and runner/runner.go also back off
// with jitter. Each has its own cap and stopping rule. Share the policy when
// the callers need the same cap and stopping rule.
func query(ctx context.Context, client *api.GraphQLClient, operation string, vars map[string]any, data any) error {
	const attempts = 4
	backoff := time.Second
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := client.DoWithContext(ctx, operation, vars, data)
		if err == nil || attempt == attempts || !retryable(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff - rand.N(backoff/2)):
		}
		backoff = min(2*backoff, 8*time.Second)
	}
}

func retryable(err error) bool {
	var httpErr *api.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode >= 500 && httpErr.StatusCode < 600
	}
	// go-gh forwards HTTP client and response body read errors. GraphQL and
	// JSON decoding errors do not indicate a failed transport.
	var requestErr *url.Error
	var networkErr net.Error
	return errors.As(err, &requestErr) || errors.As(err, &networkErr) || errors.Is(err, io.ErrUnexpectedEOF)
}
