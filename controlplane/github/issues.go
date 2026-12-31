package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

// IssueFieldValue identifies a field by its numeric ID and single-select option.
type IssueFieldValue struct {
	FieldID int64  `json:"field_id"`
	Value   string `json:"value"`
}

// CreateIssue opens an issue and returns its repository issue number.
// The caller uses the keyed issue lookup to detect a repeat and verifies any
// supplied field values with a live read after creation.
func (c *Client) CreateIssue(ctx context.Context, title, body string, milestone int, labels []string, fields []IssueFieldValue) (int64, error) {
	var result struct{ Number int64 }
	request := struct {
		Title     string            `json:"title"`
		Body      string            `json:"body"`
		Milestone int               `json:"milestone,omitempty"`
		Labels    []string          `json:"labels,omitempty"`
		Fields    []IssueFieldValue `json:"issue_field_values,omitempty"`
	}{Title: title, Body: body, Milestone: milestone, Labels: labels, Fields: fields}
	_, err := c.restJSON(ctx, http.MethodPost, c.issuesURL(), request, &result)
	return result.Number, err
}

// SetIssueMilestone assigns an issue to a milestone, or clears it when zero.
// The caller observes the live milestone before writing or retrying.
func (c *Client) SetIssueMilestone(ctx context.Context, n, milestone int) error {
	var value *int
	if milestone != 0 {
		value = &milestone
	}
	_, err := c.restJSON(ctx, http.MethodPatch, c.issueURL(n), map[string]*int{"milestone": value}, nil)
	return err
}

// SetEpicType requests the Epic type. The caller reads the live type before
// writing and after the write, since GitHub can drop the value.
func (c *Client) SetEpicType(ctx context.Context, n int) error {
	_, err := c.restJSON(ctx, http.MethodPatch, c.issueURL(n), map[string]string{"type": issues.EpicType}, nil)
	return err
}

var relationLimitMessage = regexp.MustCompile(`(?:maximum|limit|at most|more than)[^0-9]*` + strconv.Itoa(issues.RelationLimit) + `\b`)

// RelationRejection preserves a definitive write refusal across the read-back
// that distinguishes a concurrent success, a full relation and other errors.
type RelationRejection struct {
	Reason string `json:"reason"`
	Full   bool   `json:"full,omitempty"`
}

// Detail renders a bounded diagnostic for the filing or dependency hold.
func (r RelationRejection) Detail() string {
	reason := []rune(strings.Join(strings.Fields(r.Reason), " "))
	if len(reason) > field.LineCap {
		reason = append(reason[:field.LineCap-1], '…')
	}
	return field.CodeSpan(string(reason))
}

// RejectedRelation distinguishes permanent API refusals from failed or
// unconfirmed requests. A status code by itself does not establish capacity.
func RejectedRelation(err error) *RelationRejection {
	if !WriteRefused(err) {
		return nil
	}
	var status *StatusError
	errors.As(err, &status)
	rejection := &RelationRejection{Reason: status.Error()}
	if status.Message != "" {
		rejection.Reason += ": " + status.Message
	}
	if status.Status != http.StatusUnprocessableEntity {
		return rejection
	}
	for line := range strings.SplitSeq(strings.ToLower(status.Message), "\n") {
		if relationLimitMessage.MatchString(line) &&
			(strings.Contains(line, "sub-issue") || strings.Contains(line, "sub_issue") || strings.Contains(line, "blocker") ||
				strings.Contains(line, "blocked by") || strings.Contains(line, "blocked_by") || strings.Contains(line, "dependenc")) {
			rejection.Full = true
			break
		}
	}
	return rejection
}

// SetIssueField sets one single-select field, preserving all other fields.
// The caller reads the field before writing and on retry after a lost response.
//
// Deliberate duplication: SetIssueField in kindling/internal/github/github.go
// uses the same additive endpoint. Share the write with a common REST transport.
func (c *Client) SetIssueField(ctx context.Context, n int, value IssueFieldValue) error {
	if value.FieldID <= 0 || value.Value == "" {
		return fmt.Errorf("invalid issue field value: %+v", value)
	}
	_, err := c.restJSON(ctx, http.MethodPost, c.issueURL(n)+"/issue-field-values",
		map[string][]IssueFieldValue{"issue_field_values": {value}}, nil)
	return err
}

// IssuesForIntake reads open issues and issues closed since the cutoff. A
// recent update to an old closed issue does not put it back in the corpus.
func (c *Client) IssuesForIntake(ctx context.Context, since time.Time) ([]Issue, error) {
	var result []Issue
	visit := func(node graphIssue) error {
		issue, err := c.issueSnapshot(ctx, node)
		if err == nil {
			result = append(result, issue)
		}
		return err
	}
	if _, err := c.scanIssues(ctx, true, time.Time{}, []string{"OPEN"}, visit); err != nil {
		return nil, err
	}
	// UPDATED_AT orders the scan and bounds how far back it has to read.
	// CLOSED_AT alone decides inclusion, including equality at the cutoff.
	_, err := c.scanIssues(ctx, false, since.Add(-time.Nanosecond), []string{"CLOSED"}, func(node graphIssue) error {
		if node.ClosedAt.Before(since) {
			return nil
		}
		return visit(node)
	})
	return result, err
}

// ChangedIssues reads issues of every state updated strictly after since.
func (c *Client) ChangedIssues(ctx context.Context, since time.Time) ([]Issue, time.Time, error) {
	var result []Issue
	high, err := c.scanIssues(ctx, since.IsZero(), since, []string{"OPEN", "CLOSED"}, func(node graphIssue) error {
		issue, err := c.issueSnapshot(ctx, node)
		if err == nil {
			result = append(result, issue)
		}
		return err
	})
	if err != nil {
		return nil, since, err
	}
	return result, high, nil
}

func (c *Client) scanIssues(ctx context.Context, full bool, water time.Time, states []string, visit func(graphIssue) error) (time.Time, error) {
	return scan(ctx, full, water, func(after *string) (connection[graphIssue], error) {
		data, err := graphQuery[struct{ Issues connection[graphIssue] }](ctx, c, issuesQuery,
			map[string]any{"after": after, "states": states}, optionalIssueEditHistory)
		return data.Issues, err
	}, func(node graphIssue) time.Time { return node.UpdatedAt }, visit)
}

const issueParentQuery = `query IssueParent($owner: String!, $repo: String!, $number: Int!) {
	repository(owner: $owner, name: $repo) {
		issue(number: $number) { parent { number repository { nameWithOwner } } }
	}
}`

// IssueParent reads the current parent. An existing issue without a parent
// returns a zero reference, while a missing child returns ErrNotFound.
func (c *Client) IssueParent(ctx context.Context, child int) (IssueRef, error) {
	data, err := graphQuery[struct {
		Issue *struct{ Parent *graphIssueRef }
	}](ctx, c, issueParentQuery, map[string]any{"number": child})
	if err != nil {
		return IssueRef{}, err
	}
	if data.Issue == nil {
		return IssueRef{}, ErrNotFound
	}
	if parent := data.Issue.Parent; parent != nil {
		return parent.ref(), nil
	}
	return IssueRef{}, nil
}

// AddBlockedBy links the blocker by its repository issue number. The caller
// reads the dependency before writing and after an unconfirmed write.
//
// Deliberate duplication: AddBlockedBy in kindling/internal/github/github.go
// writes the same dependency. Share the write with a common REST transport.
func (c *Client) AddBlockedBy(ctx context.Context, issue, blocker int) error {
	id, err := c.issueDatabaseID(ctx, blocker)
	if err != nil {
		return err
	}
	path := fmt.Sprintf("/issues/%d/dependencies/blocked_by", issue)
	_, err = c.restJSON(ctx, http.MethodPost, c.repoURL(path), map[string]int64{"issue_id": id}, nil)
	return err
}

// RemoveBlockedBy unlinks one blocker by issue number. The caller reads the
// live edge before writing and checks its absence to detect a repeated unlink.
//
// The dependency endpoint is the same one used by RemoveBlockedBy in
// kindling/internal/github/github.go, whose caller has the database ID.
func (c *Client) RemoveBlockedBy(ctx context.Context, issue, blocker int) error {
	id, err := c.issueDatabaseID(ctx, blocker)
	if err != nil {
		return err
	}
	path := fmt.Sprintf("/issues/%d/dependencies/blocked_by/%d", issue, id)
	_, err = c.restJSON(ctx, http.MethodDelete, c.repoURL(path), nil, nil)
	return err
}

// AddSubIssue links a child in the target repository without replacing any
// existing parent. The caller reads the parent before writing and on retry.
func (c *Client) AddSubIssue(ctx context.Context, parent IssueRef, child int) error {
	id, err := c.issueDatabaseID(ctx, child)
	if err != nil {
		return err
	}
	owner, repo, ok := strings.Cut(parent.Repository, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return fmt.Errorf("invalid parent repository %q", parent.Repository)
	}
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/sub_issues", url.PathEscape(owner), url.PathEscape(repo), parent.Number)
	_, err = c.restJSON(ctx, http.MethodPost, c.baseURL+path, map[string]int64{"sub_issue_id": id}, nil)
	return err
}

// AppIssuesSince lists the App's issues, including closed ones, updated since
// the given time. The returned snapshots carry the fields used in keyed lookup.
func (c *Client) AppIssuesSince(ctx context.Context, since time.Time) ([]Issue, error) {
	return c.appIssues(ctx, url.Values{"since": {since.UTC().Format(time.RFC3339)}})
}

// AppIssuesInMilestone lists the App's open and closed issues in a milestone.
func (c *Client) AppIssuesInMilestone(ctx context.Context, milestone int) ([]Issue, error) {
	return c.appIssues(ctx, url.Values{"milestone": {strconv.Itoa(milestone)}})
}

// OpenMilestoneIssueNumbers lists the open issues currently in a milestone.
func (c *Client) OpenMilestoneIssueNumbers(ctx context.Context, milestone int) ([]int, error) {
	query := url.Values{"milestone": {strconv.Itoa(milestone)}, "state": {"open"}}
	var result []int
	err := c.listRepositoryIssues(ctx, query, func(item issueRow) {
		result = append(result, item.Number)
	})
	return result, err
}

type issueRow struct {
	Number      int
	Body, State string
	StateReason string `json:"state_reason"`
	User        struct{ ID int64 }
	PullRequest json.RawMessage `json:"pull_request"`
}

func (c *Client) listRepositoryIssues(ctx context.Context, query url.Values, visit func(issueRow)) error {
	query.Set("per_page", "100")
	return readRESTList(ctx, c, c.issuesURL()+"?"+query.Encode(), func(item issueRow) bool {
		if item.PullRequest == nil {
			visit(item)
		}
		return true
	})
}

func (c *Client) appIssues(ctx context.Context, query url.Values) ([]Issue, error) {
	id, slug, err := c.appAccount(ctx)
	if err != nil {
		return nil, err
	}
	query.Set("state", "all")
	query.Set("creator", appLogin(slug))
	var result []Issue
	err = c.listRepositoryIssues(ctx, query, func(item issueRow) {
		if item.User.ID == id {
			result = append(result, Issue{
				Number:      item.Number,
				Body:        item.Body,
				State:       strings.ToUpper(item.State),
				StateReason: strings.ToUpper(item.StateReason),
				Author:      Actor{ID: id, Bot: true},
			})
		}
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// CloseIssue sets the issue's state to closed as completed. The caller reads
// the current state before writing and reads it again if the response is lost.
//
// Deliberate duplication: CloseIssue in kindling/internal/github/github.go
// sets the same state and reason through Kindling's GitHub client. Share the
// write when the clients use a common request path for issue updates.
func (c *Client) CloseIssue(ctx context.Context, n int) error {
	return c.patchIssue(ctx, n, issueState{State: "closed", Reason: "completed"})
}

// CloseObsoleteIssue sets the issue's state to closed as not planned. The
// caller checks the issue's state to recover a lost response.
//
// Deliberate duplication: CloseObsoleteIssue in kindling/internal/github/github.go
// sets the same state and reason. Share the write when the clients use a common
// request path for issue updates.
func (c *Client) CloseObsoleteIssue(ctx context.Context, n int) error {
	return c.patchIssue(ctx, n, issueState{State: "closed", Reason: "not_planned"})
}

// CloseIssueAsDuplicate closes n as a duplicate of issue number of.
func (c *Client) CloseIssueAsDuplicate(ctx context.Context, n, of int) error {
	id, err := c.issueDatabaseID(ctx, of)
	if err != nil {
		return err
	}
	return c.patchIssue(ctx, n, issueState{State: "closed", Reason: "duplicate", DuplicateID: id})
}

func (c *Client) issueDatabaseID(ctx context.Context, n int) (int64, error) {
	var issue struct{ ID int64 }
	if err := c.getJSON(ctx, c.issueURL(n), &issue); err != nil {
		return 0, fmt.Errorf("read issue #%d: %w", n, err)
	}
	if issue.ID <= 0 {
		return 0, fmt.Errorf("issue #%d has no usable database ID", n)
	}
	return issue.ID, nil
}

// ReopenIssue sets the issue's state to open.
func (c *Client) ReopenIssue(ctx context.Context, n int) error {
	return c.patchIssue(ctx, n, issueState{State: "open"})
}

// EditIssueBody replaces only the body. WorkItem observes the intended output
// and its App edit before deciding whether a lost response needs a retry.
func (c *Client) EditIssueBody(ctx context.Context, n int, body string) error {
	return c.editIssue(ctx, n, nil, body)
}

// EditIssueTitleAndBody updates the title and body together. The caller reads
// both live fields and compares them with the desired title and body marker
// before repeating the write.
func (c *Client) EditIssueTitleAndBody(ctx context.Context, n int, title, body string) error {
	return c.editIssue(ctx, n, &title, body)
}

func (c *Client) editIssue(ctx context.Context, n int, title *string, body string) error {
	request := struct {
		Title *string `json:"title,omitempty"`
		Body  string  `json:"body"`
	}{Title: title, Body: body}
	_, err := c.restJSON(ctx, http.MethodPatch, c.issueURL(n), request, nil)
	return err
}

// Labels reads live label membership for an issue or pull request.
func (c *Client) Labels(ctx context.Context, n int) ([]string, error) {
	return c.listLabels(ctx, fmt.Sprintf("/issues/%d/labels?per_page=100", n))
}

type IssueEvent struct {
	ID    int64  `json:"id"`
	Event string `json:"event"`
	Actor struct {
		ID int64 `json:"id"`
	} `json:"actor"`
	Milestone struct {
		Title string `json:"title"`
	} `json:"milestone"`
	Label struct {
		Name string `json:"name"`
	} `json:"label"`
	CreatedAt time.Time `json:"created_at"`
}

// IssueTimeline reads an issue or pull request timeline in GitHub's order.
//
// Deliberate duplication: IssueTimeline in kindling/internal/github/github.go
// reads the same endpoint. Share the reader with a common REST transport.
func (c *Client) IssueTimeline(ctx context.Context, n int) ([]IssueEvent, error) {
	var events []IssueEvent
	err := c.restPages(c.issueURL(n)+"/timeline?per_page=100", 0, func(next string) (string, error) {
		var page []IssueEvent
		link, err := c.restJSON(ctx, http.MethodGet, next, nil, &page)
		events = append(events, page...)
		return link, err
	})
	return events, err
}

// RepositoryLabels reads the label names available to an issue at creation.
func (c *Client) RepositoryLabels(ctx context.Context) ([]string, error) {
	return c.listLabels(ctx, "/labels?per_page=100")
}

func (c *Client) listLabels(ctx context.Context, path string) ([]string, error) {
	var labels []string
	err := c.restPages(c.repoURL(path), 0, func(next string) (string, error) {
		var page []struct{ Name string }
		link, err := c.restJSON(ctx, http.MethodGet, next, nil, &page)
		for _, label := range page {
			labels = append(labels, label.Name)
		}
		return link, err
	})
	return labels, err
}

// EnsureLabel adds a label if absent. The live label read detects a repeat,
// including when the response to a successful write was lost.
func (c *Client) EnsureLabel(ctx context.Context, n int, label string) error {
	labels, err := c.Labels(ctx, n)
	if err != nil {
		return err
	}
	for _, current := range labels {
		if issues.SameLabel(current, label) {
			return nil
		}
	}
	return c.AddLabel(ctx, n, label)
}

// AddLabel sets a label. Repeating the write preserves set membership.
//
// Deliberate duplication: AddLabel in kindling/internal/github/github.go also
// sets a label. Share the write when the clients use a common REST transport.
func (c *Client) AddLabel(ctx context.Context, n int, label string) error {
	_, err := c.restJSON(ctx, http.MethodPost, c.repoURL(fmt.Sprintf("/issues/%d/labels", n)),
		map[string][]string{"labels": {label}}, nil)
	return err
}

// RemoveLabel clears one label. If it is already absent, including after a
// successful delete whose response was lost, GitHub returns 404.
func (c *Client) RemoveLabel(ctx context.Context, n int, label string) error {
	_, err := c.restJSON(ctx, http.MethodDelete, c.issueURL(n)+"/labels/"+url.PathEscape(label), nil, nil)
	var status *StatusError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// DeleteComment addresses one comment. The keyed caller skips absent comments
// on retry and also accepts a 404 if a prior delete landed.
func (c *Client) DeleteComment(ctx context.Context, id int64) error {
	_, err := c.restJSON(ctx, http.MethodDelete, c.repoURL(fmt.Sprintf("/issues/comments/%d", id)), nil, nil)
	return err
}

type issueState struct {
	State       string `json:"state"`
	Reason      string `json:"state_reason,omitempty"`
	DuplicateID int64  `json:"duplicate_issue_id,omitempty"`
}

func (c *Client) patchIssue(ctx context.Context, n int, state issueState) error {
	_, err := c.restJSON(ctx, http.MethodPatch, c.issueURL(n), state, nil)
	return err
}

func (c *Client) issuesURL() string {
	return c.repoURL("/issues")
}

func (c *Client) issueURL(n int) string {
	return fmt.Sprintf("%s/%d", c.issuesURL(), n)
}
