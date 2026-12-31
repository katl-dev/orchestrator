// Package github reads and writes the target repository as Kindling's GitHub App.
package github

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
)

// Deliberate duplication: controlplane/github/app.go also has a Client.
// Kindling refreshes earlier, retries a 401 and supplies tokens to workspace
// git. Revisit sharing the App machinery if a third client needs it.
type Client struct {
	Repo    string // owner/name
	rest    *api.RESTClient
	graphQL *api.GraphQLClient
	auth    *appTransport
	log     *slog.Logger
	// Serialize native display updates with Kindling's own issue closes.
	issueStatusMu sync.Mutex
}

// New returns a client for repo, owner/name, signed in as the given App.
// A nil transport sends requests to GitHub. Tests substitute one.
func New(repo string, app App, transport http.RoundTripper, log *slog.Logger) (*Client, error) {
	owner, name, _ := strings.Cut(repo, "/")
	if owner == "" || name == "" || strings.Contains(name, "/") {
		return nil, errors.New("expected GitHub repository in owner/name form")
	}
	if app.ID <= 0 {
		return nil, errors.New("GitHub App ID must be positive")
	}
	key, err := parsePrivateKey(app.Key)
	if err != nil {
		return nil, err
	}
	next := newTransport(transport, log)
	auth := &appTransport{
		appID:          strconv.FormatInt(app.ID, 10),
		key:            key,
		now:            time.Now,
		repo:           name,
		repositoryPath: url.PathEscape(owner) + "/" + url.PathEscape(name),
		next:           next,
		raw: &http.Client{
			Transport:     next,
			Timeout:       requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	// Explicit options keep gh's host and credentials out of resolution.
	// The auth transport replaces the placeholder before sending a request.
	opts := api.ClientOptions{
		Host:         "github.com",
		APIHost:      apiHost,
		AuthToken:    "kindling-app",
		Transport:    auth,
		Timeout:      requestTimeout,
		LogIgnoreEnv: true,
	}
	rest, err := api.NewRESTClient(opts)
	if err != nil {
		return nil, err
	}
	graphQL, err := api.NewGraphQLClient(opts)
	if err != nil {
		return nil, err
	}
	return &Client{Repo: repo, rest: rest, graphQL: graphQL, auth: auth, log: next.log}, nil
}

type Milestone struct {
	Number int `json:"number"`
}

type Issue struct {
	RepositoryURL string `json:"repository_url"`
	ID            int64  `json:"id"` // what the dependencies API names an issue by
	Number        int    `json:"number"`
	Title         string `json:"title"`
	Body          string `json:"body"`
	State         string `json:"state"`
	// StateReason is why a closed issue closed: completed, not_planned,
	// duplicate or reopened. It is empty for an issue closed before GitHub kept
	// reasons.
	StateReason string  `json:"state_reason"`
	User        User    `json:"user"`
	Labels      []Label `json:"labels"`
	// Set when the issue is a pull request; the issues API returns both.
	PullRequest  *IssuePR     `json:"pull_request"`
	Dependencies Dependencies `json:"issue_dependencies_summary"`
	// SubIssues counts the issue's sub-issues; an issue with any is a parent.
	SubIssues SubIssuesSummary `json:"sub_issues_summary"`
	// Parent is the local parent's number, or 0 if there is no local parent.
	// Only GraphQL reads set it; ParentOf also handles REST.
	Parent int `json:"-"`
	// ParentURL is the API URL of the issue's parent, empty for none. Only REST
	// reads set it.
	ParentURL string     `json:"parent_issue_url"`
	ClosedAt  *time.Time `json:"closed_at"`
	// UpdatedAt moves on any change to the issue itself, a comment included.
	UpdatedAt time.Time `json:"updated_at"`
	// Type is the issue's type, nil for an issue without one.
	Type        *IssueType        `json:"type"`
	FieldValues []IssueFieldValue `json:"issue_field_values,omitempty"`
	Milestone   *Milestone        `json:"milestone"`
}

// MilestoneNumber returns the repository-local milestone number, or zero.
func (i Issue) MilestoneNumber() int {
	if i.Milestone == nil {
		return 0
	}
	return i.Milestone.Number
}

type IssueType struct {
	Name string `json:"name"`
}

type IssueFieldValue struct {
	FieldID   int64               `json:"issue_field_id"`
	FieldName string              `json:"issue_field_name,omitempty"`
	Option    *SingleSelectOption `json:"single_select_option"`
	DataType  string              `json:"data_type,omitempty"`
	Value     any                 `json:"value,omitempty"`
}

type SingleSelectOption struct {
	Name string `json:"name"`
}

// FieldOption returns the selected option for the named field, if any.
func (i Issue) FieldOption(name string) string {
	return i.fieldOption(func(v IssueFieldValue) bool { return v.FieldName == name })
}

// FieldOptionByID reads a selection even when REST omitted the field's name.
func (i Issue) FieldOptionByID(id int64) string {
	return i.fieldOption(func(v IssueFieldValue) bool { return v.FieldID == id })
}

func (i Issue) fieldOption(matches func(IssueFieldValue) bool) string {
	for _, v := range i.FieldValues {
		if v.Option != nil && matches(v) {
			return v.Option.Name
		}
	}
	return ""
}

// FieldText returns the text for the named field, if any.
func (i Issue) FieldText(name string) string {
	return i.fieldText(func(v IssueFieldValue) bool { return v.FieldName == name })
}

// FieldTextByID reads text even when REST omitted the field's name.
func (i Issue) FieldTextByID(id int64) string {
	return i.fieldText(func(v IssueFieldValue) bool { return v.FieldID == id })
}

func (i Issue) fieldText(matches func(IssueFieldValue) bool) string {
	for _, v := range i.FieldValues {
		if !matches(v) || v.Option != nil || v.DataType != "" && v.DataType != "text" {
			continue
		}
		if value, ok := v.Value.(string); ok {
			return value
		}
	}
	return ""
}

// ParentOf returns the number of i's parent, 0 for none and for a parent in
// another repository.
func (c *Client) ParentOf(i Issue) int {
	if i.Parent != 0 {
		return i.Parent
	}
	_, tail, ok := strings.Cut(i.ParentURL, "/repos/"+c.Repo+"/issues/")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(tail)
	if err != nil || n < 1 {
		return 0
	}
	return n
}

type SubIssuesSummary struct {
	Total int `json:"total"` // open and closed
}

// IssuePR is what the issues API says of a pull request.
type IssuePR struct {
	MergedAt *string `json:"merged_at"`
}

type Dependencies struct {
	BlockedBy int `json:"blocked_by"` // open issues blocking this one
}

func (i Issue) HasLabel(name string) bool {
	for _, l := range i.Labels {
		if l.Name == name {
			return true
		}
	}
	return false
}

type User struct {
	Login string `json:"login"`
}

type Label struct {
	Name string `json:"name"`
}

type PR struct {
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	Number int    `json:"number"`
	NodeID string `json:"node_id"` // what GraphQL names it by
	State  string `json:"state"`   // open or closed
	Draft  bool   `json:"draft"`
	Merged bool   `json:"merged"`
	Head   struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	MergedAt       *string `json:"merged_at"`
	MergeCommitSHA string  `json:"merge_commit_sha"`
	HTMLURL        string  `json:"html_url"`
	Labels         []Label `json:"labels"`
	// Set only by PR, which reads one pull request: GitHub computes
	// mergeability on demand and leaves it null until it has.
	Mergeable      *bool  `json:"mergeable"`
	MergeableState string `json:"mergeable_state"` // dirty when it conflicts with its base
}

// HeadIn reports whether the head branch belongs to repo. A deleted head
// repository is reported as null by GitHub.
func (p *PR) HeadIn(repo string) bool {
	return p.Head.Repo != nil && strings.EqualFold(p.Head.Repo.FullName, repo)
}

func (p *PR) HasLabel(name string) bool {
	return slices.ContainsFunc(p.Labels, func(l Label) bool { return l.Name == name })
}

// Conflicts reports whether GitHub found a conflict with the base. Unknown
// mergeability counts as no conflict.
func (p *PR) Conflicts() bool {
	return p.Mergeable != nil && !*p.Mergeable && p.MergeableState == "dirty"
}

type Comment struct {
	ID        int64     `json:"id"`
	User      User      `json:"user"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Job is one GitHub Actions job.
type Job struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`     // queued, in_progress, completed, waiting, ...
	Conclusion string `json:"conclusion"` // success, failure, cancelled, skipped, timed_out, action_required, neutral
	URL        string `json:"html_url"`
}

// api sends one REST request. body, when not nil, is sent as JSON.
func (c *Client) api(ctx context.Context, method, path string, body any) ([]byte, error) {
	out, _, err := c.request(ctx, method, path, body)
	return out, err
}

func (c *Client) request(ctx context.Context, method, path string, body any) ([]byte, http.Header, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		r = bytes.NewReader(b)
	}
	resp, err := c.rest.RequestWithContext(ctx, method, path, r)
	if err != nil {
		return nil, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	return out, resp.Header, nil
}

var nextPage = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// list decodes every page of an endpoint that returns a JSON array.
func list[T any](ctx context.Context, c *Client, path string) ([]T, error) {
	var all []T
	err := c.readPages(ctx, path, func(out []byte) error {
		var page []T
		if err := json.Unmarshal(out, &page); err != nil {
			return err
		}
		all = append(all, page...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return all, nil
}

// readPages decodes each response body and follows its Link header to the next.
//
// Deliberate duplication: restPages in controlplane/github/rest.go follows Link
// headers through the App transport. Share it when both clients use one transport.
func (c *Client) readPages(ctx context.Context, path string, decode func([]byte) error) error {
	for path != "" {
		out, header, err := c.request(ctx, "GET", path, nil)
		if err != nil {
			return err
		}
		if err := decode(out); err != nil {
			return fmt.Errorf("decode %s: %w", path, err)
		}
		path = ""
		if m := nextPage.FindStringSubmatch(header.Get("Link")); m != nil {
			path = m[1]
		}
	}
	return nil
}

func (c *Client) listIssues(ctx context.Context, path string) ([]Issue, error) {
	issues, err := list[Issue](ctx, c, path)
	if err != nil {
		return nil, err
	}
	c.nameFields(ctx, c.Repo, issues)
	return issues, nil
}

func (c *Client) DefaultBranch(ctx context.Context) (string, error) {
	out, err := c.api(ctx, "GET", "repos/"+c.Repo, nil)
	if err != nil {
		return "", err
	}
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return "", err
	}
	return r.DefaultBranch, nil
}

// OpenIssues lists open issues, not pull requests, carrying every label given.
func (c *Client) OpenIssues(ctx context.Context, labels []string) ([]Issue, error) {
	path := "repos/" + c.Repo + "/issues?state=open&per_page=100"
	if len(labels) > 0 {
		path += "&labels=" + strings.Join(labels, ",")
	}
	all, err := c.listIssues(ctx, path)
	if err != nil {
		return nil, err
	}
	issues := all[:0]
	for _, i := range all {
		if i.PullRequest == nil {
			issues = append(issues, i)
		}
	}
	return issues, nil
}

// Items lists issues and pull requests in every state, those updated at or
// after since when it is not zero.
func (c *Client) Items(ctx context.Context, since time.Time) ([]Issue, error) {
	path := "repos/" + c.Repo + "/issues?state=all&per_page=100"
	if !since.IsZero() {
		path += "&since=" + since.UTC().Format(time.RFC3339)
	}
	return c.listIssues(ctx, path)
}

func (c *Client) Issue(ctx context.Context, n int) (Issue, error) {
	return c.issue(ctx, c.Repo, n)
}

func (c *Client) issue(ctx context.Context, repo string, n int) (Issue, error) {
	out, err := c.api(ctx, "GET", fmt.Sprintf("repos/%s/issues/%d", repo, n), nil)
	if err != nil {
		return Issue{}, err
	}
	var issues [1]Issue
	if err := json.Unmarshal(out, &issues[0]); err != nil {
		return Issue{}, err
	}
	c.nameFields(ctx, repo, issues[:])
	return issues[0], nil
}

// ErrIssueBodyChanged reports a stale guarded issue edit.
var ErrIssueBodyChanged = errors.New("issue changed before body edit")

// SetIssueBody updates an open issue whose body still matches expected and
// verifies the stored text. A retry after a lost response reads the intended
// body and skips the patch.
func (c *Client) SetIssueBody(ctx context.Context, n int, body, expected string) error {
	i, err := c.Issue(ctx, n)
	if err != nil {
		return err
	}
	if i.State != "open" || i.PullRequest != nil {
		return ErrIssueBodyChanged
	}
	if i.Body == body {
		return nil
	}
	if i.Body != expected {
		return ErrIssueBodyChanged
	}
	if _, err := c.api(ctx, "PATCH", fmt.Sprintf("repos/%s/issues/%d", c.Repo, n), map[string]any{"body": body}); err != nil {
		return err
	}
	i, err = c.Issue(ctx, n)
	if err == nil && i.Body != body {
		err = fmt.Errorf("issue #%d does not yet have the requested body", n)
	}
	return err
}

// SubIssues lists issue n's sub-issues, open and closed.
func (c *Client) SubIssues(ctx context.Context, n int) ([]Issue, error) {
	return c.listIssues(ctx, fmt.Sprintf("repos/%s/issues/%d/sub_issues?per_page=100", c.Repo, n))
}

// CloseIssue closes issue n as completed. Closing a closed issue changes
// nothing.
func (c *Client) CloseIssue(ctx context.Context, n int) error {
	return c.closeIssue(ctx, n, "completed")
}

// CloseObsoleteIssue closes issue n as not planned.
func (c *Client) CloseObsoleteIssue(ctx context.Context, n int) error {
	return c.closeIssue(ctx, n, "not_planned")
}

func (c *Client) closeIssue(ctx context.Context, n int, reason string) error {
	c.issueStatusMu.Lock()
	defer c.issueStatusMu.Unlock()
	_, err := c.api(ctx, "PATCH", fmt.Sprintf("repos/%s/issues/%d", c.Repo, n), map[string]any{"state": "closed", "state_reason": reason})
	return err
}

// PRForBranch returns the open pull request whose head is branch, or else the
// most recent closed one, or nil.
// Observation is what a reconcile reads of an issue and of the pull request
// from its branch.
type Observation struct {
	Issue      Issue
	Blockers   []Issue // the open ones
	BranchHead string  // the commit the branch points at, or empty when it does not exist
	PR         *PR     // as PRForBranch chooses it
	PRComments []Comment
}

// Observe reads issue n, its open blockers, where branch points, and the pull
// request from branch with its comments. It reads over REST, a request for
// each, because a reconcile mostly finds nothing changed: each read is then
// answered from the transport's cache, which costs no rate limit, where one
// GraphQL query would cost a point every time.
func (c *Client) Observe(ctx context.Context, n int, branch string) (Observation, error) {
	var o Observation
	var err error
	if o.Issue, err = c.Issue(ctx, n); err != nil {
		return o, err
	}
	o.Issue.Parent = c.ParentOf(o.Issue)
	if o.Issue.Dependencies.BlockedBy > 0 {
		all, err := c.BlockedBy(ctx, n)
		if err != nil {
			return o, err
		}
		o.Blockers = slices.DeleteFunc(all, func(b Issue) bool { return b.State != "open" })
	}

	out, err := c.api(ctx, "GET", fmt.Sprintf("repos/%s/git/ref/heads/%s", c.Repo, branch), nil)
	switch {
	case IsNotFound(err):
	case err != nil:
		return o, err
	default:
		var ref struct {
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if err := json.Unmarshal(out, &ref); err != nil {
			return o, err
		}
		o.BranchHead = ref.Object.SHA
	}

	if o.PR, err = c.PRForBranch(ctx, branch); err != nil || o.PR == nil {
		return o, err
	}
	if o.PR.State == "open" {
		// The list leaves out mergeability, which only a read of the one pull
		// request reports.
		if o.PR, err = c.PR(ctx, o.PR.Number); err != nil {
			return o, err
		}
	}
	o.PRComments, err = c.Comments(ctx, o.PR.Number)
	return o, err
}

func (c *Client) PRForBranch(ctx context.Context, branch string) (*PR, error) {
	owner, _, _ := strings.Cut(c.Repo, "/")
	prs, err := list[PR](ctx, c, fmt.Sprintf("repos/%s/pulls?state=all&per_page=100&head=%s:%s", c.Repo, owner, branch))
	if err != nil {
		return nil, err
	}
	markMergedPRs(prs)
	return choosePR(prs), nil
}

// choosePR returns the open pull request among a branch's, or else the most
// recent closed one, or nil.
func choosePR(prs []PR) *PR {
	var found *PR
	for i := range prs {
		p := &prs[i]
		if p.State == "open" {
			return p
		}
		if found == nil || p.Number > found.Number {
			found = p
		}
	}
	return found
}

// OpenPRs lists the open pull requests.
func (c *Client) OpenPRs(ctx context.Context) ([]PR, error) {
	return list[PR](ctx, c, fmt.Sprintf("repos/%s/pulls?state=open&per_page=100", c.Repo))
}

// RecentClosedPRs reads only the first page of the most recently updated
// closed pull requests.
func (c *Client) RecentClosedPRs(ctx context.Context) ([]PR, error) {
	path := fmt.Sprintf("repos/%s/pulls?state=closed&sort=updated&direction=desc&per_page=100", c.Repo)
	out, err := c.api(ctx, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	var prs []PR
	if err := json.Unmarshal(out, &prs); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	markMergedPRs(prs)
	return prs, nil
}

// MergedPRs reads the full closed history. Updated order cannot bound merge
// time: an old pull request can be edited after a recent one merged.
func (c *Client) MergedPRs(ctx context.Context) ([]PR, error) {
	prs, err := list[PR](ctx, c, fmt.Sprintf("repos/%s/pulls?state=closed&per_page=100", c.Repo))
	if err != nil {
		return nil, err
	}
	markMergedPRs(prs)
	return slices.DeleteFunc(prs, func(p PR) bool { return !p.Merged }), nil
}

// The list endpoint indicates a merge through merged_at.
func markMergedPRs(prs []PR) {
	for i := range prs {
		prs[i].Merged = prs[i].MergedAt != nil
	}
}

// PR reads one pull request, including its mergeability.
func (c *Client) PR(ctx context.Context, n int) (*PR, error) {
	out, err := c.api(ctx, "GET", fmt.Sprintf("repos/%s/pulls/%d", c.Repo, n), nil)
	if err != nil {
		return nil, err
	}
	var p PR
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, err
	}
	p.Merged = p.Merged || p.MergedAt != nil
	return &p, nil
}

type PRFile struct {
	Filename         string `json:"filename"`
	Status           string `json:"status"`
	PreviousFilename string `json:"previous_filename"`
	Patch            string `json:"patch"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
}

// PRFiles lists up to 3000 changed files. GitHub omits patches for binary or
// very large files.
func (c *Client) PRFiles(ctx context.Context, n int) ([]PRFile, error) {
	return list[PRFile](ctx, c, fmt.Sprintf("repos/%s/pulls/%d/files?per_page=100", c.Repo, n))
}

// FileAt reads a file in the target repository at ref.
//
// Deliberate duplication: FileAt in controlplane/github/contents.go reads the
// same material with GraphQL. Share it when Kindling can use that GitHub
// client and read the blob without following symlinks.
func (c *Client) FileAt(ctx context.Context, path, ref string) (string, error) {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	endpoint := fmt.Sprintf("repos/%s/contents/%s?ref=%s", c.Repo, strings.Join(parts, "/"), url.QueryEscape(ref))
	out, err := c.api(ctx, "GET", endpoint, nil)
	if err != nil {
		return "", err
	}

	// The contents API also represents a directory as a JSON array.
	if bytes.HasPrefix(bytes.TrimSpace(out), []byte("[")) {
		return "", fmt.Errorf("%s is not a file", path)
	}
	var file struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(out, &file); err != nil {
		return "", err
	}
	if file.Type != "file" {
		return "", fmt.Errorf("%s is not a file", path)
	}
	if file.Encoding != "base64" {
		return "", fmt.Errorf("%s is too large to read here", path)
	}
	// DecodeString ignores the newlines in GitHub's base64 content.
	content, err := base64.StdEncoding.DecodeString(file.Content)
	return string(content), err
}

// BlockedBy lists the issues GitHub records as blocking issue n.
func (c *Client) BlockedBy(ctx context.Context, n int) ([]Issue, error) {
	return c.listIssues(ctx, fmt.Sprintf("repos/%s/issues/%d/dependencies/blocked_by?per_page=100", c.Repo, n))
}

// Blocking lists the issues that issue n blocks, as GitHub records them.
func (c *Client) Blocking(ctx context.Context, n int) ([]Issue, error) {
	return c.listIssues(ctx, fmt.Sprintf("repos/%s/issues/%d/dependencies/blocking?per_page=100", c.Repo, n))
}

// AddBlockedBy records that the issue with ID blocker blocks issue n. GitHub
// refuses a repeat, so callers read BlockedBy first.
//
// Deliberate duplication: AddBlockedBy in controlplane/github/issues.go writes
// the same dependency. Share the write with a common REST transport.
func (c *Client) AddBlockedBy(ctx context.Context, n int, blocker int64) error {
	_, err := c.api(ctx, "POST", fmt.Sprintf("repos/%s/issues/%d/dependencies/blocked_by", c.Repo, n), map[string]any{"issue_id": blocker})
	return err
}

// RemoveBlockedBy removes the record that the issue with ID blocker blocks
// issue n. GitHub refuses to remove one it does not hold, so callers read
// BlockedBy first.
func (c *Client) RemoveBlockedBy(ctx context.Context, n int, blocker int64) error {
	_, err := c.api(ctx, "DELETE", fmt.Sprintf("repos/%s/issues/%d/dependencies/blocked_by/%d", c.Repo, n, blocker), nil)
	return err
}

// AddSubIssue makes the issue with ID child a sub-issue of parent. GitHub
// refuses a child that already has a parent, so callers read the parent first.
func (c *Client) AddSubIssue(ctx context.Context, parent int, child int64) error {
	_, err := c.api(ctx, "POST", fmt.Sprintf("repos/%s/issues/%d/sub_issues", c.Repo, parent), map[string]any{"sub_issue_id": child})
	return err
}

// ReplaceSubIssue moves a child to parent. Only the caller's fresh observation
// of the recorded old parent permits replacement. The caller reads back the move.
func (c *Client) ReplaceSubIssue(ctx context.Context, parent int, child Issue, oldParent int) error {
	if oldParent == 0 || c.ParentOf(child) != oldParent {
		return fmt.Errorf("issue #%d does not have expected parent #%d", child.Number, oldParent)
	}
	_, err := c.api(ctx, "POST", fmt.Sprintf("repos/%s/issues/%d/sub_issues", c.Repo, parent), map[string]any{"sub_issue_id": child.ID, "replace_parent": true})
	return err
}

// IsNotFound reports whether a request failed because what it names does not
// exist or was deleted.
func IsNotFound(err error) bool {
	var httpErr *api.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusGone
	}
	var graphErr *api.GraphQLError
	return errors.As(err, &graphErr) && len(graphErr.Errors) > 0 && graphErr.Match("NOT_FOUND", "repository.issue")
}

// IsRateLimited reports whether the request was held back or rejected for
// exceeding a GitHub rate limit.
func IsRateLimited(err error) bool {
	var limited *ErrRateLimited
	var response *api.HTTPError
	return errors.As(err, &limited) || errors.As(err, &response) &&
		(response.StatusCode == http.StatusTooManyRequests ||
			response.StatusCode == http.StatusForbidden && rateLimitHeader(response.StatusCode, response.Headers) != "")
}

// IsRefused reports whether GitHub rejected the request with a non-rate-limit
// 400, 403 or 422.
func IsRefused(err error) bool {
	var e *api.HTTPError
	if !errors.As(err, &e) || rateLimitHeader(e.StatusCode, e.Headers) != "" {
		return false
	}
	switch e.StatusCode {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

type issueFieldInput struct {
	ID    int64  `json:"field_id"`
	Value string `json:"value"`
}

// CreateIssue opens an issue with the given type, field options and milestone when supplied.
// A caller detects a repeat by listing the issues first. GitHub can drop field
// values silently, so the caller checks the returned issue.
func (c *Client) CreateIssue(ctx context.Context, title, body string, labels []string, typ string, fields map[int64]string, milestone int) (Issue, error) {
	req := map[string]any{"title": title, "body": body, "labels": labels}
	if typ != "" {
		req["type"] = typ
	}
	if milestone > 0 {
		req["milestone"] = milestone
	}
	if len(fields) > 0 {
		values := make([]issueFieldInput, 0, len(fields))
		for id, option := range fields {
			values = append(values, issueFieldInput{ID: id, Value: option})
		}
		req["issue_field_values"] = values
	}
	out, err := c.api(ctx, "POST", "repos/"+c.Repo+"/issues", req)
	if err != nil {
		return Issue{}, err
	}
	var i Issue
	return i, json.Unmarshal(out, &i)
}

// SetIssueField sets one text field, preserving all other fields. Callers read
// the issue before writing, so a retry skips a write that already took effect.
//
// Deliberate duplication: SetIssueField in controlplane/github/issues.go uses
// the same additive endpoint. Share the write with a common REST transport.
func (c *Client) SetIssueField(ctx context.Context, n int, fieldID int64, value string) error {
	result, err := c.addIssueField(ctx, n, fieldID, value)
	if err == nil && result.FieldTextByID(fieldID) != value {
		err = fmt.Errorf("GitHub did not confirm the value for issue field %d", fieldID)
	}
	return err
}

// AddIssueFieldOption sets an option without replacing the issue's other fields.
// The caller reads the field before retrying to detect a lost response.
func (c *Client) AddIssueFieldOption(ctx context.Context, n int, fieldID int64, value string) error {
	_, err := c.addIssueField(ctx, n, fieldID, value)
	return err
}

func (c *Client) addIssueField(ctx context.Context, n int, fieldID int64, value string) (Issue, error) {
	if fieldID <= 0 || value == "" {
		return Issue{}, fmt.Errorf("invalid issue field value for field %d", fieldID)
	}
	path := fmt.Sprintf("repos/%s/issues/%d/issue-field-values", c.Repo, n)
	request := map[string][]issueFieldInput{"issue_field_values": {{ID: fieldID, Value: value}}}
	out, err := c.api(ctx, http.MethodPost, path, request)
	if err != nil {
		return Issue{}, err
	}
	var result Issue
	if err := json.Unmarshal(out, &result.FieldValues); err != nil {
		return Issue{}, fmt.Errorf("decode issue field values: %w", err)
	}
	return result, nil
}

// RemoveLabel clears a label. GitHub refuses to remove one the issue does not
// carry, so callers check first.
func (c *Client) RemoveLabel(ctx context.Context, n int, label string) error {
	_, err := c.api(ctx, "DELETE", fmt.Sprintf("repos/%s/issues/%d/labels/%s", c.Repo, n, url.PathEscape(label)), nil)
	return err
}

// SetIssueType sets issue n's type and returns the issue GitHub answers with.
// GitHub drops a type it will not set without an error, so a caller checks the
// returned issue's Type.
func (c *Client) SetIssueType(ctx context.Context, n int, typ string) (Issue, error) {
	out, err := c.api(ctx, "PATCH", fmt.Sprintf("repos/%s/issues/%d", c.Repo, n), map[string]any{"type": typ})
	if err != nil {
		return Issue{}, err
	}
	var i Issue
	return i, json.Unmarshal(out, &i)
}

// Behind reports whether head lacks commits that base has, so that merging
// it would combine it with changes its CI never saw.
//
// Deliberate duplication: Compare in controlplane/github/merge.go reads the
// same comparison. Share it when both clients use a common REST transport.
func (c *Client) Behind(ctx context.Context, base, head string) (bool, error) {
	out, err := c.api(ctx, "GET", fmt.Sprintf("repos/%s/compare/%s...%s", c.Repo, base, head), nil)
	if err != nil {
		return false, err
	}
	var cmp struct {
		BehindBy int `json:"behind_by"`
	}
	if err := json.Unmarshal(out, &cmp); err != nil {
		return false, err
	}
	return cmp.BehindBy > 0, nil
}

// Merge squash-merges a pull request with the given commit title and message,
// only while its head is still head, so a push after the decision to merge
// makes it fail instead of merging untested code. A repeat after a lost
// response fails because the pull request is already merged, which the next
// observation shows.
//
// Deliberate duplication: SquashMerge in controlplane/github/merge.go makes
// the same guarded squash write. Share it with a common REST transport.
func (c *Client) Merge(ctx context.Context, n int, head, title, message string) error {
	_, err := c.api(ctx, "PUT", fmt.Sprintf("repos/%s/pulls/%d/merge", c.Repo, n), map[string]any{
		"sha":            head,
		"merge_method":   "squash",
		"commit_title":   title,
		"commit_message": message,
	})
	return err
}

// Head returns the commit a branch points at.
func (c *Client) Head(ctx context.Context, branch string) (string, error) {
	out, err := c.api(ctx, "GET", fmt.Sprintf("repos/%s/commits/%s", c.Repo, branch), nil)
	if err != nil {
		return "", err
	}
	var r struct {
		SHA string `json:"sha"`
	}
	return r.SHA, json.Unmarshal(out, &r)
}

// CommitMessage returns a commit's full message.
func (c *Client) CommitMessage(ctx context.Context, sha string) (string, error) {
	out, err := c.api(ctx, "GET", fmt.Sprintf("repos/%s/commits/%s", c.Repo, sha), nil)
	if err != nil {
		return "", err
	}
	var r struct {
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	return r.Commit.Message, json.Unmarshal(out, &r)
}

// CreatePR opens a pull request. GitHub allows one open pull request per head
// and base, so a repeat after a lost response fails; callers look the pull
// request up by branch before creating one.
func (c *Client) CreatePR(ctx context.Context, head, base, title, body string, draft bool) (int, error) {
	out, err := c.api(ctx, "POST", "repos/"+c.Repo+"/pulls", map[string]any{
		"head":  head,
		"base":  base,
		"title": title,
		"body":  body,
		"draft": draft,
	})
	if err != nil {
		return 0, err
	}
	var p PR
	return p.Number, json.Unmarshal(out, &p)
}

// ClosePR closes the pull request. The caller checks its state first so a
// retry after a lost response can skip the patch.
func (c *Client) ClosePR(ctx context.Context, n int) error {
	_, err := c.api(ctx, "PATCH", fmt.Sprintf("repos/%s/pulls/%d", c.Repo, n), map[string]any{"state": "closed"})
	return err
}

// EditPR sets the title and body of a pull request.
//
// Deliberate duplication: EditPullRequest in controlplane/github/pulls.go also sets both fields.
// Share the operation when both clients use the same REST transport or a third client needs it.
func (c *Client) EditPR(ctx context.Context, n int, title, body string) error {
	_, err := c.api(ctx, "PATCH", fmt.Sprintf("repos/%s/pulls/%d", c.Repo, n), map[string]any{"title": title, "body": body})
	return err
}

// MarkReady takes a pull request out of draft, which only GraphQL can do. It
// reads the pull request first, so a repeat finds it ready and writes nothing.
func (c *Client) MarkReady(ctx context.Context, n int) error {
	p, err := c.PR(ctx, n)
	if err != nil || !p.Draft {
		return err
	}
	const mutation = `mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { clientMutationId } }`
	if err := c.graphQL.DoWithContext(ctx, mutation, map[string]any{"id": p.NodeID}, nil); err != nil {
		return fmt.Errorf("mark pull request %d ready: %w", n, err)
	}
	return nil
}

// Enqueue guards the observed head so a push after the decision to queue
// makes the write fail. The caller detects a repeat by reading isInMergeQueue
// first, and GitHub refuses a second entry for a pull request already queued.
//
// Deliberate duplication: Enqueue in controlplane/github/merge.go sends the
// same guarded mutation. Share it when both clients use one transport.
func (c *Client) Enqueue(ctx context.Context, n int, head string) error {
	p, err := c.PR(ctx, n)
	if err != nil {
		return err
	}
	const mutation = `mutation($id: ID!, $head: GitObjectID!) {
  enqueuePullRequest(input: {pullRequestId: $id, expectedHeadOid: $head}) { mergeQueueEntry { id } }
}`
	if err := c.graphQL.DoWithContext(ctx, mutation, map[string]any{"id": p.NodeID, "head": head}, nil); err != nil {
		return fmt.Errorf("enqueue pull request %d: %w", n, err)
	}
	return nil
}

// EnsureRepositoryLabel creates a missing label, preserving existing colours.
// A fresh lookup settles a lost create response on the next pass.
func (c *Client) EnsureRepositoryLabel(ctx context.Context, name, color string) error {
	path := "repos/" + c.Repo + "/labels"
	_, err := c.api(ctx, "GET", path+"/"+url.PathEscape(name), nil)
	if !IsNotFound(err) {
		return err
	}
	_, err = c.api(ctx, "POST", path, map[string]string{"name": name, "color": color})
	return err
}

// AddLabel sets a label. Repeating it is a no-op.
//
// Deliberate duplication: AddLabel in controlplane/github/issues.go sets
// the same label membership. Share it with a common REST transport.
func (c *Client) AddLabel(ctx context.Context, n int, label string) error {
	_, err := c.api(ctx, "POST", fmt.Sprintf("repos/%s/issues/%d/labels", c.Repo, n), map[string]any{"labels": []string{label}})
	return err
}

func (c *Client) Comments(ctx context.Context, n int) ([]Comment, error) {
	return list[Comment](ctx, c, fmt.Sprintf("repos/%s/issues/%d/comments?per_page=100", c.Repo, n))
}

type IssueEvent struct {
	ID        int64     `json:"id"`
	Event     string    `json:"event"`
	Actor     User      `json:"actor"`
	Label     Label     `json:"label"`
	CreatedAt time.Time `json:"created_at"`
}

func (c *Client) IssueEvents(ctx context.Context, n int) ([]IssueEvent, error) {
	return list[IssueEvent](ctx, c, fmt.Sprintf("repos/%s/issues/%d/events?per_page=100", c.Repo, n))
}

// IssueTimeline includes comments in the same order as other timeline events.
//
// Deliberate duplication: IssueTimeline in controlplane/github/issues.go reads
// the same endpoint. Share the reader with a common REST transport.
func (c *Client) IssueTimeline(ctx context.Context, n int) ([]IssueEvent, error) {
	return list[IssueEvent](ctx, c, fmt.Sprintf("repos/%s/issues/%d/timeline?per_page=100", c.Repo, n))
}

type Review struct {
	ID          int64     `json:"id"`
	User        User      `json:"user"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	CommitID    string    `json:"commit_id"`
	SubmittedAt time.Time `json:"submitted_at"`
}

func (c *Client) Reviews(ctx context.Context, n int) ([]Review, error) {
	return list[Review](ctx, c, fmt.Sprintf("repos/%s/pulls/%d/reviews?per_page=100", c.Repo, n))
}

type ReviewComment struct {
	User      User      `json:"user"`
	Path      string    `json:"path"`
	Line      *int      `json:"line"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

func (c *Client) ReviewComments(ctx context.Context, n int) ([]ReviewComment, error) {
	return list[ReviewComment](ctx, c, fmt.Sprintf("repos/%s/pulls/%d/comments?per_page=100", c.Repo, n))
}

// CreateComment adds a comment to an issue or pull request. It is not safe to
// repeat by itself: a caller detects a repeat by reading the comments first.
//
// Deliberate duplication: CreateComment in controlplane/github/comments.go also
// creates a conversation comment. Share it with a common REST transport.
func (c *Client) CreateComment(ctx context.Context, n int, body string) (Comment, error) {
	out, err := c.api(ctx, "POST", fmt.Sprintf("repos/%s/issues/%d/comments", c.Repo, n), map[string]any{"body": body})
	if err != nil {
		return Comment{}, err
	}
	var comment Comment
	err = json.Unmarshal(out, &comment)
	return comment, err
}

// UpdateComment rewrites the addressed comment. The same body is safe to retry.
// Deliberate duplication: UpdateComment in controlplane/github/comments.go also rewrites a conversation comment. Share it with a common REST transport.
func (c *Client) UpdateComment(ctx context.Context, id int64, body string) error {
	_, err := c.api(ctx, "PATCH", fmt.Sprintf("repos/%s/issues/comments/%d", c.Repo, id), map[string]any{"body": body})
	return err
}

// Jobs returns the jobs of every GitHub Actions run on a commit, each at its
// latest attempt. CI is read through Actions rather than the checks API
// because a fine-grained token with Actions read access cannot read checks.
func (c *Client) Jobs(ctx context.Context, sha string) ([]Job, error) {
	runs, err := c.actionRuns(ctx, url.Values{"head_sha": {sha}, "per_page": {"100"}})
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.ID)
	}
	return c.runJobs(ctx, ids)
}

// MergeGroupRun holds the jobs and workflow revision of a selected run.
type MergeGroupRun struct {
	ID      int64
	HeadSHA string
	Path    string
	Jobs    []Job
}

// MergeGroupJobs returns the newest run per workflow that tested
// the PR's queue entry and the head SHA of the newest matching run, if present.
// Only the PR prefix of the branch ref identifies the entry.
func (c *Client) MergeGroupJobs(ctx context.Context, base string, n int, since time.Time) ([]MergeGroupRun, string, error) {
	runs, err := c.actionRuns(ctx, url.Values{
		"event":    {"merge_group"},
		"created":  {">=" + since.UTC().Format(time.RFC3339)},
		"per_page": {"100"},
	})
	if err != nil {
		return nil, "", err
	}
	prefix := fmt.Sprintf("gh-readonly-queue/%s/pr-%d-", base, n)
	newest := map[int64]actionRun{}
	var latest actionRun
	for _, run := range runs {
		if strings.HasPrefix(run.HeadBranch, prefix) && !run.CreatedAt.Before(since) {
			if run.ID > newest[run.WorkflowID].ID {
				newest[run.WorkflowID] = run
			}
			if run.ID > latest.ID {
				latest = run
			}
		}
	}
	var selected []MergeGroupRun
	for _, run := range slices.SortedFunc(maps.Values(newest), func(a, b actionRun) int {
		return cmp.Compare(a.ID, b.ID)
	}) {
		jobs, err := c.jobsForRun(ctx, run.ID)
		if err != nil {
			return nil, "", err
		}
		path, _, _ := strings.Cut(run.Path, "@")
		selected = append(selected, MergeGroupRun{ID: run.ID, HeadSHA: run.HeadSHA, Path: path, Jobs: jobs})
	}
	return selected, latest.HeadSHA, nil
}

type actionRun struct {
	ID         int64     `json:"id"`
	WorkflowID int64     `json:"workflow_id"`
	HeadBranch string    `json:"head_branch"`
	HeadSHA    string    `json:"head_sha"`
	Path       string    `json:"path"`
	CreatedAt  time.Time `json:"created_at"`
}

func (c *Client) actionRuns(ctx context.Context, query url.Values) ([]actionRun, error) {
	out, err := c.api(ctx, "GET", fmt.Sprintf("repos/%s/actions/runs?%s", c.Repo, query.Encode()), nil)
	if err != nil {
		return nil, err
	}
	var page struct {
		WorkflowRuns []actionRun `json:"workflow_runs"`
	}
	if err := json.Unmarshal(out, &page); err != nil {
		return nil, err
	}
	return page.WorkflowRuns, nil
}

func (c *Client) runJobs(ctx context.Context, ids []int64) ([]Job, error) {
	var jobs []Job
	for _, id := range ids {
		runJobs, err := c.jobsForRun(ctx, id)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, runJobs...)
	}
	return jobs, nil
}

func (c *Client) jobsForRun(ctx context.Context, id int64) ([]Job, error) {
	var jobs []Job
	path := fmt.Sprintf("repos/%s/actions/runs/%d/jobs?per_page=100", c.Repo, id)
	err := c.readPages(ctx, path, func(out []byte) error {
		var page struct {
			Jobs []Job `json:"jobs"`
		}
		if err := json.Unmarshal(out, &page); err != nil {
			return err
		}
		jobs = append(jobs, page.Jobs...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return jobs, nil
}

// FailureAnnotations returns the failure messages on a job's check run.
//
// Deliberate duplication: FirstFailureAnnotation in
// controlplane/github/check_evidence.go reads the same endpoint. Share the
// annotation reader when both clients use one REST transport.
func (c *Client) FailureAnnotations(ctx context.Context, id int64) ([]string, error) {
	type annotation struct {
		Level   string `json:"annotation_level"`
		Message string `json:"message"`
	}
	rows, err := list[annotation](ctx, c, fmt.Sprintf("repos/%s/check-runs/%d/annotations?per_page=100", c.Repo, id))
	if err != nil {
		return nil, err
	}
	var messages []string
	for _, row := range rows {
		if row.Level == "failure" {
			messages = append(messages, row.Message)
		}
	}
	return messages, nil
}

// JobLog returns the log of a GitHub Actions job.
func (c *Client) JobLog(ctx context.Context, id int64) (string, error) {
	out, err := c.api(ctx, "GET", fmt.Sprintf("repos/%s/actions/jobs/%d/logs", c.Repo, id), nil)
	return string(out), err
}
