// Package githubtest is a GitHub for tests: it answers kindling's requests from
// a state file, so its writes can be observed and made to fail. It depends on
// github and leaf packages only, never on control.
package githubtest

import (
	"cmp"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type State struct {
	RepositoryLabels map[string]string
	Issue            github.Issue
	PR               *github.PR
	OtherPRs         []github.PR
	OmitListMergeSHA bool
	// PRReviews are the GitHub reviews of the pull request.
	PRReviews []github.Review
	// Timeline holds comments and label events in the order they occurred.
	Timeline map[int][]github.IssueEvent
	// EventTime overrides the GitHub clock for testing whole-second ties.
	EventTime time.Time
	// MergedSHA is the head guard of the last merge request.
	MergedSHA       string
	NextComment     int
	RenderedWork    map[string]any
	ClosingPRs      map[int][]int
	Comments        map[int][]github.Comment
	Behind          int
	BehindHeads     map[string]int // overrides Behind for individual heads
	CIStatus        string
	CIConclusion    string
	MergeQueueOn    bool
	Queued          bool
	OtherQueued     map[int]bool // queue membership of other pull requests
	Enqueued        int
	QueueAdded      time.Time
	HeadDate        time.Time
	MergeGroupRuns  []MergeGroupRun
	MergeGroupReads int
	Workflows       map[string]map[string]string // workflow content by group SHA and path
	Annotations     map[int64][]string           // absent job IDs return a permissions refusal
	ListGraph       bool                         // this fixture exercises resync as well as individual reconciles
	// Unlisted holds open issues the resync's issue list omits, as if read before they reopened.
	Unlisted map[int]bool
	// ListedOpen holds issues the REST list still shows as open after they close.
	ListedOpen map[int]bool
	Message    string
	// Parent and Blockers are issue 7's parent and open blockers. SubIssues
	// lists each parent's sub-issues, and Others the other issues by number,
	// with the parent and blockers each has.
	Parent             int
	Blockers           []github.Issue
	SubIssues          map[int][]github.Issue
	Others             map[int]OtherIssue
	DeletedIssue       int // if nonzero, its comment collection returns 404
	ChildLimit         int // sub-issues a parent holds, or zero for GitHub's limit
	Writes             []string
	IssueStatusID      string
	StatusSchemaError  bool
	MissingIssueStatus string
	StatusUnavailable  bool
	// FailAt fails the write of that number, once. With Lost the write takes
	// effect and only its response is lost.
	FailAt int
	Lost   bool
	// FailOn fails the next matching request, such as "POST issues".
	// GET requests can include the query string to distinguish list views.
	FailOn string

	// Edges maps an issue's number to the numbers of the issues blocking it.
	// HideEdges accepts new links of that waiting issue into Hidden, which no
	// read shows. ForeignBlockers are blockers GitHub lists from other
	// repositories.
	Edges           map[int][]int
	HideEdges       int
	Hidden          map[int][]int
	ForeignBlockers map[int][]github.Issue
	// RefuseLink rejects this dependency POST with 422, optionally after
	// recording the edge as if another writer had installed it.
	RefuseLink           string
	LinkVisibleOnRefusal bool
	BlockerOnRefusal     int // another writer uses the last available place
	// Parents maps an issue's number to its parent's, as a sub-issue write set
	// it. HideParent accepts writes under that parent and shows none.
	Parents              map[int]int
	ParentRepos          map[int]string // overrides the repository of a GraphQL parent
	HideParent           int
	RefuseParent         int // refuse attaching to this parent
	ChildOnParentRefusal int // competing child takes the last place before refusal
	// DropType makes a PATCH leave the type unchanged, as GitHub does for a
	// sign-in without the access.
	DropType bool
	// DropFieldValues makes GitHub silently discard submitted field values.
	DropFieldValues    bool
	OmitPriorityField  bool
	OmitPriorityOption string
	// IncludePullRequestField makes the text field visible to the App.
	IncludePullRequestField bool
	// RefuseFieldValues rejects a create or update carrying a field. FieldRateLimited
	// makes that response a rate limit instead of a validation error.
	RefuseFieldValues bool
	FieldRateLimited  bool
	StripFieldNames   bool
	FailFieldLookup   bool
	// PRTitle and PRBody hold the last title and body created or edited.
	PRTitle string
	PRBody  string
	// TrackPR reads open heads from the repository and stores new pull
	// requests. ListIssues enables the issue list during a resync test.
	TrackPR    bool
	ListIssues bool
	// MainSHA is the head of the default branch, and MainJobs and MainLog the
	// jobs and the log of the failed one that its Actions runs have.
	MainSHA  string
	MainJobs []github.Job
	MainLog  string
}

type MergeGroupRun struct {
	ID         int64        `json:"id"`
	WorkflowID int64        `json:"workflow_id"`
	HeadBranch string       `json:"head_branch"`
	HeadSHA    string       `json:"head_sha"`
	Path       string       `json:"path"`
	CreatedAt  time.Time    `json:"created_at"`
	Conclusion string       `json:"conclusion"`
	Jobs       []github.Job `json:"jobs"`
}

// Update changes issue n, whether it is issue 7 or one of Others.
func (st *State) Update(n int, change func(*github.Issue)) {
	if n == st.Issue.Number {
		change(&st.Issue)
		return
	}
	o, ok := st.Others[n]
	if !ok {
		return
	}
	change(&o.Issue)
	st.Others[n] = o
}

// Find returns the issue numbered n with its sub-issue summary, whether read
// on its own or embedded as a blocker.
func (st *State) Find(n int) (github.Issue, bool) {
	o, ok := st.Others[n]
	i := o.Issue
	if n == st.Issue.Number {
		i, ok = st.Issue, true
	}
	i.SubIssues.Total = max(i.SubIssues.Total, len(st.SubIssues[n]))
	return i, ok
}

// All returns every issue as the REST list shows it, issue 7 first.
func (st *State) All() []github.Issue {
	all := []github.Issue{st.View(st.Issue.Number)}
	for _, n := range slices.Sorted(maps.Keys(st.Others)) {
		all = append(all, st.View(n))
	}
	return all
}

// View returns issue n as REST shows it: with its parent and the count of its
// open blockers.
func (st *State) View(n int) github.Issue {
	i, _ := st.Find(n)
	if parent := st.ParentOf(n); parent != 0 && i.ParentURL == "" {
		i.ParentURL = "https://api.github.com/repos/" + st.parentRepo(n) + "/issues/" + strconv.Itoa(parent)
	}
	for _, b := range st.allBlockers(n) {
		if b.State == "open" {
			i.Dependencies.BlockedBy++
		}
	}
	return i
}

func (st *State) LinkedBlockers(n int) []github.Issue {
	found := []github.Issue{}
	for _, b := range st.Edges[n] {
		i, _ := st.Find(b)
		found = append(found, i)
	}
	return found
}

type OtherIssue struct {
	Issue    github.Issue
	Parent   int
	Blockers []github.Issue
}

func LoadState(path string) *State {
	b, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	st := &State{}
	if err := json.Unmarshal(b, st); err != nil {
		panic(err)
	}
	return st
}

func (st *State) Save(path string) {
	b, err := json.Marshal(st)
	if err != nil {
		panic(err)
	}
	// Reconcile and its resync can read the tracker concurrently.
	f, err := os.CreateTemp(filepath.Dir(path), "tracker-")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.Write(b); err != nil {
		panic(err)
	}
	if err := f.Close(); err != nil {
		panic(err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		panic(err)
	}
}

func (st *State) eventTime() time.Time {
	if !st.EventTime.IsZero() {
		return st.EventTime
	}
	return time.Now().UTC()
}

func (st *State) appendEvent(n int, e github.IssueEvent) {
	if st.Timeline == nil {
		st.Timeline = map[int][]github.IssueEvent{}
	}
	st.Timeline[n] = append(st.Timeline[n], e)
}

func (st *State) AddComment(n int, author, body string) github.Comment {
	st.NextComment++
	id := st.NextComment
	c := github.Comment{
		ID:        int64(id),
		User:      github.User{Login: author},
		Body:      body,
		HTMLURL:   "https://gh.test/c/" + strconv.Itoa(id),
		CreatedAt: st.eventTime(),
	}
	st.Comments[n] = append(st.Comments[n], c)
	st.appendEvent(n, github.IssueEvent{ID: c.ID, Event: "commented", CreatedAt: c.CreatedAt})
	return c
}

func (st *State) AddPRLabel(name, login string) {
	st.PR.Labels = st.AddLabel(st.PR.Number, st.PR.Labels, name, login)
}

// AddLabel and dropLabel return the labels of issue or pull request n after a
// change by login. Like GitHub, they record an event only for a real change.
func (st *State) AddLabel(n int, labels []github.Label, name, login string) []github.Label {
	label := github.Label{Name: name}
	if slices.Contains(labels, label) {
		return labels
	}
	st.labelEvent(n, "labeled", label, login)
	return append(labels, label)
}

func (st *State) DropLabel(n int, labels []github.Label, name, login string) []github.Label {
	label := github.Label{Name: name}
	if !slices.Contains(labels, label) {
		return labels
	}
	st.labelEvent(n, "unlabeled", label, login)
	return slices.DeleteFunc(labels, func(l github.Label) bool { return l == label })
}

func (st *State) labelEvent(n int, event string, label github.Label, login string) {
	st.appendEvent(n, github.IssueEvent{
		ID:        int64(len(st.Timeline[n]) + 1),
		Event:     event,
		Actor:     github.User{Login: login},
		Label:     label,
		CreatedAt: st.eventTime(),
	})
}

// addIssueEvent records a state change of issue or pull request n on the timeline.
func (st *State) addIssueEvent(n int, event github.IssueEvent) {
	event.CreatedAt = st.eventTime()
	st.appendEvent(n, event)
}

func (st *State) SetIssueState(n int, state, reason string) {
	st.Update(n, func(i *github.Issue) {
		if i.State != state {
			event := "closed"
			if state == "open" {
				event = "reopened"
			}
			st.addIssueEvent(n, github.IssueEvent{Event: event})
			i.UpdatedAt = time.Now().UTC()
		}
		i.State, i.StateReason = state, reason
	})
	for _, subs := range st.SubIssues {
		for k := range subs {
			if subs[k].Number == n {
				subs[k].State, subs[k].StateReason = state, reason
			}
		}
	}
}

// GitHub answers kindling's GitHub requests from a state file, so
// reconcile runs against a GitHub whose writes can be observed and can fail.
type GitHub struct {
	File          string
	Origin        string // the repository whose branches GitHub reports, empty for tracker-only fixtures
	BeforeRequest func() error
}

var fakeAppKey = sync.OnceValues(func() ([]byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), nil
})

// Serialize requests against each state file. Status reads record calls while
// jobs may also be publishing results through a copy of the same transport.
var Locks sync.Map // state file path -> *sync.Mutex

func App(t *testing.T) github.App {
	t.Helper()
	key, err := fakeAppKey()
	if err != nil {
		t.Fatal(err)
	}
	return github.App{ID: 12, Key: key}
}

func (g GitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if g.BeforeRequest != nil {
		if err := g.BeforeRequest(); err != nil {
			return nil, err
		}
	}
	rec := httptest.NewRecorder()
	g.Serve(rec, r)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

func (g GitHub) Serve(w http.ResponseWriter, r *http.Request) {
	lock, _ := Locks.LoadOrStore(g.File, new(sync.Mutex))
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	st := LoadState(g.File)
	var body map[string]any
	if r.Body != nil {
		if b, _ := io.ReadAll(r.Body); len(b) > 0 {
			if err := json.Unmarshal(b, &body); err != nil {
				panic(err)
			}
		}
	}
	out := func(v any) {
		if st.StripFieldNames && r.Method == "GET" {
			switch issues := v.(type) {
			case github.Issue:
				v = stripFakeFieldNames(issues)
			case []github.Issue:
				for j := range issues {
					issues[j] = stripFakeFieldNames(issues[j])
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	apiError := func(status int, message string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		out(map[string]string{"message": message})
	}
	// The escaped path keeps a label's slash inside its segment.
	route := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	const homePrefix = "repos/o/r/"
	if len(route) >= len(homePrefix) && strings.EqualFold(route[:len(homePrefix)], homePrefix) {
		route = route[len(homePrefix):]
	}
	parts := strings.Split(route, "/")

	switch route {
	case "installation":
		out(map[string]int{"id": 34})
		return
	case "app/installations/34/access_tokens":
		out(map[string]any{"token": "fixture-token", "expires_at": time.Now().Add(time.Hour)})
		return
	case "app":
		out(map[string]string{"slug": "me"})
		return
	case "users/me%5Bbot%5D":
		out(github.Account{Login: "me[bot]", ID: 56})
		return
	}

	if r.Method == "GET" && (st.FailOn == "GET "+route || st.FailOn == "GET "+route+"?"+r.URL.RawQuery) {
		st.FailOn = ""
		st.Save(g.File)
		http.Error(w, "injected failure", http.StatusInternalServerError)
		return
	}
	if route == "graphql" && strings.HasPrefix(body["query"].(string), "query") {
		vars := body["variables"].(map[string]any)
		n, reading := vars["n"]
		switch {
		case strings.Contains(body["query"].(string), "planningStatuses("):
			st.Writes = append(st.Writes, "status options")
			st.Save(g.File)
			if st.StatusSchemaError {
				out(map[string]any{"errors": []any{map[string]string{"message": "Field planningStatuses does not exist"}}})
				return
			}
			if st.StatusUnavailable {
				out(map[string]any{"data": map[string]any{"repository": map[string]any{"planningStatuses": nil}}})
				return
			}
			var options []map[string]any
			for _, name := range []string{"Todo", "In Progress", "In Review", "Done", "Not planned", "Duplicate"} {
				if name == st.MissingIssueStatus {
					continue
				}
				state := "OPEN"
				if name == "Done" || name == "Not planned" || name == "Duplicate" {
					state = "CLOSED"
				}
				options = append(options, map[string]any{"name": name, "id": "option-" + name, "category": map[string]string{"state": state}})
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"planningStatuses": map[string]any{"nodes": options}}}})
		case strings.Contains(body["query"].(string), "status { id }"):
			st.Writes = append(st.Writes, "status read")
			st.Save(g.File)
			ghIssue, _ := st.Find(int(n.(float64)))
			value := map[string]any{"id": "content", "state": strings.ToUpper(ghIssue.State), "status": map[string]string{"id": st.IssueStatusID}}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"issue": value}}})
		case vars["branch"] != nil:
			pr := g.pull(st)
			queued := st.Queued
			for _, other := range st.OtherPRs {
				if vars["pr"] == float64(other.Number) {
					pr = &other
					queued = st.OtherQueued[other.Number]
					break
				}
			}
			if pr == nil || vars["pr"] != float64(pr.Number) {
				http.Error(w, "no such pull request", http.StatusNotFound)
				return
			}
			var queue any
			if vars["branch"] == "main" && st.MergeQueueOn {
				queue = map[string]string{"id": "queue"}
			}
			events := []map[string]time.Time{}
			if !st.QueueAdded.IsZero() {
				events = append(events, map[string]time.Time{"createdAt": st.QueueAdded})
			}
			commit := map[string]any{"oid": pr.Head.SHA, "committedDate": st.HeadDate}
			pull := map[string]any{
				"isInMergeQueue": queued,
				"commits":        map[string]any{"nodes": []any{map[string]any{"commit": commit}}},
				"timelineItems":  map[string]any{"nodes": events},
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"mergeQueue": queue, "pullRequest": pull}}})
		case vars["timeline"] != nil:
			work := st.RenderedWork
			if prs, ok := st.ClosingPRs[int(n.(float64))]; ok {
				var nodes []any
				for _, pr := range prs {
					nodes = append(nodes, map[string]any{"number": pr, "repository": map[string]any{"nameWithOwner": "o/r"}})
				}
				work = map[string]any{"closedByPullRequestsReferences": map[string]any{"nodes": nodes}}
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"issue": work}}})
		case reading: // IssueGraph
			number := int(n.(float64))
			var node map[string]any
			if _, exists := st.Find(number); exists || !st.ListGraph {
				node = st.issueNode(number)
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"issue": node}}})
		case strings.Contains(body["query"].(string), "issueFields("):
			if st.FailFieldLookup {
				apiError(http.StatusForbidden, "injected field lookup failure")
				return
			}
			nodes := []any{}
			if !st.OmitPriorityField {
				var options []map[string]string
				for _, name := range fakePriorityOptions {
					if name != st.OmitPriorityOption {
						options = append(options, map[string]string{"name": name})
					}
				}
				nodes = append(nodes, map[string]any{
					"__typename":     "IssueFieldSingleSelect",
					"fullDatabaseId": strconv.FormatInt(PriorityID, 10),
					"name":           "Priority",
					"options":        options,
				})
			}
			if st.IncludePullRequestField {
				nodes = append(nodes, map[string]any{
					"__typename":     "IssueFieldText",
					"fullDatabaseId": strconv.FormatInt(PullRequestFieldID, 10),
					"name":           "Pull request",
				})
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"issueFields": map[string]any{"nodes": nodes}}}})
		default: // OpenIssueGraph, the resync's issue list
			if !st.ListIssues && !st.ListGraph {
				http.Error(w, "unexpected issue list", http.StatusNotFound)
				return
			}
			nodes := []map[string]any{}
			for _, i := range st.All() {
				if i.State != "open" || st.Unlisted[i.Number] {
					continue
				}
				node := st.issueNode(i.Number)
				if !strings.Contains(body["query"].(string), " body ") {
					delete(node, "body")
				}
				if !strings.Contains(body["query"].(string), "issueFieldValues(") {
					delete(node, "issueFieldValues")
				}
				nodes = append(nodes, node)
			}
			issues := map[string]any{"nodes": nodes, "pageInfo": map[string]any{"hasNextPage": false}}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"issues": issues}}})
		}
		return
	}
	if r.Method != "GET" {
		write := r.Method + " " + route
		if route == "graphql" {
			switch query := body["query"].(string); {
			case strings.Contains(query, "setIssueStatus"):
				write = "status update"
			}
		}
		st.Writes = append(st.Writes, write)
		fail := len(st.Writes) == st.FailAt
		if st.FailOn == write || (st.FailOn == "close "+route && r.Method == "PATCH" && body["state"] == "closed") {
			fail, st.FailOn = true, ""
		}
		if fail && !st.Lost {
			st.Save(g.File)
			http.Error(w, "injected failure", http.StatusInternalServerError)
			return
		}
		values, _ := body["issue_field_values"].([]any)
		if len(values) > 0 && st.RefuseFieldValues {
			st.Save(g.File)
			if st.FieldRateLimited {
				w.Header().Set("Retry-After", "60")
				apiError(http.StatusForbidden, "secondary rate limit")
			} else {
				apiError(http.StatusUnprocessableEntity, "field value refused")
			}
			return
		}
		var answer any = map[string]any{}
		switch {
		case write == "status update":
			vars := body["variables"].(map[string]any)
			if vars["issue"] != "content" {
				apiError(http.StatusUnprocessableEntity, "invalid status update")
				return
			}
			st.IssueStatusID = vars["status"].(string)
			// Like GitHub, a status mutation can change the issue's state.
			switch st.IssueStatusID {
			case "option-Done":
				st.SetIssueState(st.Issue.Number, "closed", "completed")
			case "option-Not planned", "option-Duplicate":
				st.SetIssueState(st.Issue.Number, "closed", "not_planned")
			default:
				if st.Issue.State == "closed" {
					st.SetIssueState(st.Issue.Number, "open", "reopened")
				}
			}
			answer = map[string]any{"data": map[string]any{"setIssueStatus": map[string]string{"clientMutationId": ""}}}
		case r.Method == "POST" && route == "pulls":
			st.PRTitle, _ = body["title"].(string)
			st.PRBody, _ = body["body"].(string)
			if st.TrackPR {
				p := OpenPR(g.branchHead(body["head"].(string)), true)
				p.Head.Ref = body["head"].(string)
				if st.PR != nil {
					p.Number = st.PR.Number + 1
				}
				defaultPullRequest(p)
				st.PR, answer = p, p
			}
		case r.Method == "PUT" && st.PR != nil && route == "pulls/"+strconv.Itoa(st.PR.Number)+"/merge":
			st.MergedSHA, _ = body["sha"].(string)
		case r.Method == "PATCH" && parts[0] == "pulls":
			if state, ok := body["state"].(string); ok {
				st.PR.Head.SHA = g.pull(st).Head.SHA
				st.PR.State = state
			} else {
				st.PRTitle, _ = body["title"].(string)
				st.PRBody, _ = body["body"].(string)
			}
		case r.Method == "POST" && route == "issues":
			// Issues opened in a test are numbered from 100.
			n := 100
			for _, ok := st.Find(n); ok; _, ok = st.Find(n) {
				n++
			}
			i := github.Issue{
				ID:     int64(n) * 1000,
				Number: n,
				State:  "open",
				User:   github.User{Login: "me"},
				Title:  body["title"].(string),
				Body:   body["body"].(string),
			}
			for _, l := range body["labels"].([]any) {
				i.Labels = append(i.Labels, github.Label{Name: l.(string)})
			}
			if typ, ok := body["type"].(string); ok {
				i.Type = &github.IssueType{Name: typ}
			}
			if milestone, ok := body["milestone"].(float64); ok {
				i.Milestone = &github.Milestone{Number: int(milestone)}
			}
			st.applyFieldValues(&i, values)
			if st.Others == nil {
				st.Others = map[int]OtherIssue{}
			}
			st.Others[n] = OtherIssue{Issue: i}
			// The create response may omit the field name.
			answer = stripFakeFieldNames(i)
		case len(parts) == 3 && parts[0] == "issues" && parts[2] == "issue-field-values" &&
			(r.Method == "POST" || r.Method == "PUT"):
			n, _ := strconv.Atoi(parts[1])
			if _, ok := st.Find(n); !ok {
				apiError(http.StatusNotFound, "no such issue")
				return
			}
			st.Update(n, func(i *github.Issue) {
				if r.Method == "PUT" {
					i.FieldValues = nil
				}
				st.applyFieldValues(i, values)
				answer = stripFakeFieldNames(*i).FieldValues
			})
		case r.Method == "POST" && parts[len(parts)-1] == "sub_issues":
			parent, _ := strconv.Atoi(parts[1])
			if st.RefuseParent == parent {
				if n := st.ChildOnParentRefusal; n != 0 {
					i, _ := st.Find(n)
					st.SubIssues[parent] = append(st.SubIssues[parent], i)
					st.Parents[n] = parent
					st.ChildOnParentRefusal, st.RefuseParent = 0, 0
				}
				st.Save(g.File)
				apiError(http.StatusUnprocessableEntity, "injected parent refusal")
				return
			}
			for _, i := range st.All() {
				if i.ID != int64(body["sub_issue_id"].(float64)) || st.HideParent == parent {
					continue
				}
				old := st.ParentOf(i.Number)
				if old == parent {
					continue
				}
				if len(st.SubIssues[parent]) >= cmp.Or(st.ChildLimit, issues.RelationLimit) || (old != 0 && body["replace_parent"] != true) {
					st.Save(g.File)
					apiError(http.StatusUnprocessableEntity, "sub-issue capacity or parent conflict")
					return
				}
				if st.Parents == nil {
					st.Parents = map[int]int{}
				}
				st.Parents[i.Number] = parent
				if st.SubIssues == nil {
					st.SubIssues = map[int][]github.Issue{}
				}
				if old != 0 {
					st.SubIssues[old] = slices.DeleteFunc(st.SubIssues[old], func(sub github.Issue) bool { return sub.Number == i.Number })
				}
				if !slices.ContainsFunc(st.SubIssues[parent], func(sub github.Issue) bool { return sub.Number == i.Number }) {
					st.SubIssues[parent] = append(st.SubIssues[parent], i)
				}
			}
		case r.Method == "POST" && parts[len(parts)-1] == "blocked_by":
			n, _ := strconv.Atoi(parts[1])
			if st.RefuseLink == write && !st.LinkVisibleOnRefusal {
				if st.BlockerOnRefusal != 0 {
					st.Edges[n] = append(st.Edges[n], st.BlockerOnRefusal)
				}
				st.Save(g.File)
				apiError(http.StatusUnprocessableEntity, "injected dependency validation refusal")
				return
			}
			edges := &st.Edges
			if st.HideEdges == n {
				edges = &st.Hidden
			}
			if *edges == nil {
				*edges = map[int][]int{}
			}
			for _, i := range st.All() {
				if i.ID == int64(body["issue_id"].(float64)) {
					(*edges)[n] = append((*edges)[n], i.Number)
				}
			}
			if st.RefuseLink == write {
				st.Save(g.File)
				apiError(http.StatusUnprocessableEntity, "injected dependency validation refusal")
				return
			}
		case r.Method == "DELETE" && len(parts) == 5 && parts[3] == "blocked_by":
			n, _ := strconv.Atoi(parts[1])
			id, _ := strconv.ParseInt(parts[4], 10, 64)
			st.Edges[n] = slices.DeleteFunc(st.Edges[n], func(b int) bool {
				i, ok := st.Find(b)
				return ok && i.ID == id
			})
		case r.Method == "PATCH" && len(parts) == 2 && parts[0] == "issues":
			n, _ := strconv.Atoi(parts[1])
			if state, ok := body["state"].(string); ok {
				reason, _ := body["state_reason"].(string)
				st.SetIssueState(n, state, reason)
				if n == 7 && state == "closed" {
					st.IssueStatusID = "option-Done"
					if reason == "not_planned" {
						st.IssueStatusID = "option-Not planned"
					}
				}
			}
			st.Update(n, func(i *github.Issue) {
				if text, ok := body["body"].(string); ok {
					i.Body = text
				}
				if typ, ok := body["type"].(string); ok && !st.DropType {
					i.Type = &github.IssueType{Name: typ}
				}
			})
			answer = st.View(n)
		case route == "graphql" && strings.Contains(body["query"].(string), "enqueuePullRequest"):
			query := body["query"].(string)
			vars := body["variables"].(map[string]any)
			pr := g.pull(st)
			if !st.MergeQueueOn || st.Queued || pr == nil || pr.Draft || pr.Conflicts() ||
				vars["id"] != pr.NodeID || vars["head"] != pr.Head.SHA || !strings.Contains(query, "expectedHeadOid: $head") {
				st.Save(g.File)
				http.Error(w, "invalid enqueue", http.StatusUnprocessableEntity)
				return
			}
			st.Queued = true
			st.Enqueued++
			st.QueueAdded = time.Now().UTC().Truncate(time.Second)
			answer = map[string]any{"data": map[string]any{"enqueuePullRequest": map[string]any{"mergeQueueEntry": map[string]string{"id": "entry"}}}}
		case route == "graphql":
			st.PR.Draft = false
		case route == "labels":
			if st.RepositoryLabels == nil {
				st.RepositoryLabels = map[string]string{}
			}
			st.RepositoryLabels[body["name"].(string)] = body["color"].(string)
		case r.Method == "POST" && len(parts) == 3 && parts[0] == "issues" && parts[2] == "labels" && st.PR != nil && parts[1] == strconv.Itoa(st.PR.Number):
			st.AddPRLabel(body["labels"].([]any)[0].(string), "me")
		case r.Method == "DELETE" && len(parts) == 4 && parts[0] == "issues" && parts[2] == "labels" && st.PR != nil && parts[1] == strconv.Itoa(st.PR.Number):
			name, _ := url.PathUnescape(parts[3])
			st.PR.Labels = st.DropLabel(st.PR.Number, st.PR.Labels, name, "me")
		case r.Method == "POST" && parts[len(parts)-1] == "comments":
			n, _ := strconv.Atoi(parts[1])
			answer = st.AddComment(n, "me", body["body"].(string))
		case r.Method == "PATCH" && parts[1] == "comments":
			id, _ := strconv.ParseInt(parts[2], 10, 64)
			found := false
			for _, cs := range st.Comments {
				for i := range cs {
					if cs[i].ID == id {
						cs[i].Body = body["body"].(string)
						found = true
					}
				}
			}
			if !found {
				st.Save(g.File)
				http.Error(w, "no such comment", http.StatusNotFound)
				return
			}
		case r.Method == "POST" && parts[len(parts)-1] == "labels":
			n, _ := strconv.Atoi(parts[1])
			l := body["labels"].([]any)[0].(string)
			st.Update(n, func(i *github.Issue) {
				i.Labels = st.AddLabel(n, i.Labels, l, "me")
			})
		case r.Method == "DELETE":
			n, _ := strconv.Atoi(parts[1])
			l := strings.ReplaceAll(parts[len(parts)-1], "%2F", "/")
			st.Update(n, func(i *github.Issue) {
				i.Labels = st.DropLabel(n, i.Labels, l, "me")
			})
		}
		st.Save(g.File)
		if fail {
			http.Error(w, "injected failure", http.StatusInternalServerError)
			return
		}
		out(answer)
		return
	}

	switch {
	case parts[0] == "labels":
		name, _ := url.PathUnescape(parts[1])
		if _, ok := st.RepositoryLabels[name]; !ok {
			http.NotFound(w, r)
			return
		}
		out(github.Label{Name: name})
	case route == "issues":
		all := st.All()
		for k := range all {
			if st.ListedOpen[all[k].Number] {
				all[k].State, all[k].StateReason, all[k].ClosedAt = "open", "", nil
			}
		}
		if r.URL.Query().Get("state") == "open" {
			all = slices.DeleteFunc(all, func(i github.Issue) bool { return i.State != "open" })
		}
		if since, err := time.Parse(time.RFC3339, r.URL.Query().Get("since")); err == nil {
			all = slices.DeleteFunc(all, func(i github.Issue) bool { return i.UpdatedAt.Before(since) })
		}
		out(all)
	case len(parts) == 2 && parts[0] == "issues":
		n, _ := strconv.Atoi(parts[1])
		if _, ok := st.Find(n); !ok {
			http.Error(w, "no such issue", http.StatusNotFound)
			return
		}
		out(st.View(n))
	case len(parts) == 3 && parts[2] == "sub_issues":
		n, _ := strconv.Atoi(parts[1])
		out(append([]github.Issue{}, st.SubIssues[n]...))
	case len(parts) == 3 && parts[2] == "comments":
		n, _ := strconv.Atoi(parts[1])
		if st.DeletedIssue != 0 && n == st.DeletedIssue {
			http.NotFound(w, r)
			return
		}
		out(append([]github.Comment{}, st.Comments[n]...))
	case len(parts) == 3 && parts[0] == "issues" && parts[2] == "events":
		n, _ := strconv.Atoi(parts[1])
		events := append([]github.IssueEvent{}, st.Timeline[n]...)
		out(slices.DeleteFunc(events, func(e github.IssueEvent) bool { return e.Event == "commented" }))
	case len(parts) == 3 && parts[0] == "issues" && parts[2] == "timeline":
		n, _ := strconv.Atoi(parts[1])
		out(append([]github.IssueEvent{}, st.Timeline[n]...))
	case len(parts) == 5 && parts[0] == "repos" && parts[3] == "issues":
		// Another repository's issue, served from the foreign blockers.
		for _, bs := range st.ForeignBlockers {
			for _, b := range bs {
				if fakeRepoOf(b) == parts[1]+"/"+parts[2] && strconv.Itoa(b.Number) == parts[4] {
					out(b)
					return
				}
			}
		}
		http.Error(w, "no such issue", http.StatusNotFound)
	case strings.HasSuffix(route, "blocked_by"):
		n, _ := strconv.Atoi(parts[1])
		out(st.allBlockers(n))
	case strings.HasSuffix(route, "/dependencies/blocking"):
		n, _ := strconv.Atoi(parts[1])
		dependants := []github.Issue{}
		for _, i := range st.All() {
			if slices.Contains(st.Edges[i.Number], n) {
				dependants = append(dependants, i)
			}
		}
		out(dependants)
	case route == "pulls":
		prs := append([]github.PR{}, st.OtherPRs...)
		state := r.URL.Query().Get("state")
		switch state {
		case "open":
			prs = slices.DeleteFunc(prs, func(pr github.PR) bool { return pr.State != "open" })
		case "closed":
			prs = slices.DeleteFunc(prs, func(pr github.PR) bool { return pr.State != "closed" })
		}
		if p := g.pull(st); p != nil && (p.State == state || state == "all" || state == "" || state == "open" && !st.TrackPR) {
			prs = append(prs, *p)
		}
		if head := r.URL.Query().Get("head"); head != "" {
			prs = slices.DeleteFunc(prs, func(pr github.PR) bool { return "o:"+pr.Head.Ref != head })
		}
		// GitHub's list says a pull request merged only by its merged_at.
		for i := range prs {
			defaultPullRequest(&prs[i])
			if prs[i].Merged && prs[i].MergedAt == nil {
				prs[i].MergedAt = new("2026-12-01T00:00:00Z")
			}
			if st.OmitListMergeSHA {
				prs[i].MergeCommitSHA = ""
			}
		}
		out(prs)
	case route == "pulls/70" && st.PR == nil || len(parts) == 2 && parts[0] == "pulls" && st.PR != nil && parts[1] == strconv.Itoa(st.PR.Number):
		out(g.pull(st))
	case len(parts) == 2 && parts[0] == "pulls":
		for _, pr := range st.OtherPRs {
			if parts[1] == strconv.Itoa(pr.Number) {
				defaultPullRequest(&pr)
				out(pr)
				return
			}
		}
		http.Error(w, "no such pull request", http.StatusNotFound)
	case route == "pulls/70/reviews":
		out(append([]github.Review{}, st.PRReviews...))
	case len(parts) == 3 && parts[0] == "pulls" && parts[2] == "reviews":
		for _, pr := range st.OtherPRs {
			if parts[1] == strconv.Itoa(pr.Number) {
				out([]github.Review{})
				return
			}
		}
		http.Error(w, "no such pull request", http.StatusNotFound)
	case len(parts) == 2 && parts[0] == "pulls":
		for _, pr := range st.OtherPRs {
			if parts[1] == strconv.Itoa(pr.Number) {
				out(pr)
				return
			}
		}
		http.Error(w, "no such pull request", http.StatusNotFound)
	case parts[0] == "compare":
		behind := st.Behind
		if _, head, ok := strings.Cut(parts[1], "..."); ok {
			if value, exists := st.BehindHeads[head]; exists {
				behind = value
			}
		}
		out(map[string]int{"behind_by": behind})
	case parts[0] == "contents":
		content, ok := st.Workflows[r.URL.Query().Get("ref")][strings.TrimPrefix(route, "contents/")]
		if !ok {
			apiError(http.StatusNotFound, "no such workflow")
			return
		}
		out(map[string]string{"type": "file", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content))})
	case len(parts) == 3 && parts[0] == "check-runs" && parts[2] == "annotations":
		id, _ := strconv.ParseInt(parts[1], 10, 64)
		messages, ok := st.Annotations[id]
		if !ok {
			apiError(http.StatusForbidden, "Resource not accessible by integration")
			return
		}
		rows := make([]map[string]string, 0, len(messages))
		for _, message := range messages {
			rows = append(rows, map[string]string{"annotation_level": "failure", "message": message})
		}
		out(rows)
	case route == "actions/runs" && r.URL.Query().Get("event") == "merge_group":
		st.MergeGroupReads++
		st.Save(g.File)
		created, ok := strings.CutPrefix(r.URL.Query().Get("created"), ">=")
		since, err := time.Parse(time.RFC3339, created)
		if !ok || err != nil {
			http.Error(w, "invalid merge-group creation filter", http.StatusBadRequest)
			return
		}
		runs := slices.DeleteFunc(st.MergeGroupRuns, func(run MergeGroupRun) bool { return run.CreatedAt.Before(since) })
		out(map[string]any{"workflow_runs": runs})
	case route == "actions/runs" && st.MainSHA != "" && r.URL.Query().Get("head_sha") == st.MainSHA:
		out(map[string]any{"workflow_runs": []any{map[string]int{"id": 2}}})
	case route == "actions/runs/2/jobs":
		out(map[string]any{"jobs": st.MainJobs})
	case strings.HasPrefix(route, "actions/jobs/") && strings.HasSuffix(route, "/logs"):
		_, _ = io.WriteString(w, st.MainLog)
	case route == "actions/runs":
		out(map[string]any{"workflow_runs": []any{map[string]int{"id": 1}}})
	case route == "actions/runs/1/jobs":
		status := st.CIStatus
		if status == "" {
			status = "completed"
		}
		conclusion := st.CIConclusion
		if conclusion == "" {
			conclusion = "success"
		}
		out(map[string]any{"jobs": []github.Job{{Status: status, Conclusion: conclusion}}})
	case len(parts) == 4 && parts[0] == "actions" && parts[1] == "runs" && parts[3] == "jobs":
		id, _ := strconv.ParseInt(parts[2], 10, 64)
		for _, run := range st.MergeGroupRuns {
			if run.ID == id {
				const pageSize = 100
				query := r.URL.Query()
				page := 1
				if raw := query.Get("page"); raw != "" {
					var err error
					page, err = strconv.Atoi(raw)
					if err != nil || page < 1 {
						http.Error(w, "invalid page", http.StatusBadRequest)
						return
					}
				}
				start := len(run.Jobs)
				if page-1 <= len(run.Jobs)/pageSize {
					start = (page - 1) * pageSize
				}
				end := min(start+pageSize, len(run.Jobs))
				if end < len(run.Jobs) {
					query.Set("page", strconv.Itoa(page+1))
					w.Header().Set("Link", "<https://api.github.com"+r.URL.EscapedPath()+"?"+query.Encode()+`>; rel="next"`)
				}
				out(map[string]any{"jobs": run.Jobs[start:end]})
				return
			}
		}
		http.Error(w, "no such run", http.StatusNotFound)
	case len(parts) > 3 && parts[0] == "git" && parts[1] == "matching-refs":
		matches := make([]map[string]any, 0)
		if g.Origin == "" {
			out(matches)
			return
		}
		prefix := "refs/" + strings.Join(parts[2:], "/")
		refs, err := exec.CommandContext(r.Context(), "git", "-C", g.Origin, "for-each-ref", "--format=%(refname) %(objectname)").Output()
		if err != nil {
			http.Error(w, "cannot list refs", http.StatusInternalServerError)
			return
		}
		for line := range strings.SplitSeq(string(refs), "\n") {
			ref, sha, ok := strings.Cut(line, " ")
			if ok && strings.HasPrefix(ref, prefix) {
				matches = append(matches, map[string]any{"ref": ref, "object": map[string]string{"sha": sha}})
			}
		}
		out(matches)
	case len(parts) == 2 && parts[0] == "commits":
		message := st.Message
		if log, err := exec.Command("git", "-C", g.Origin, "log", "-1", "--format=%B", parts[1], "--").Output(); err == nil {
			message = string(log)
		}
		out(map[string]any{"sha": st.MainSHA, "commit": map[string]string{"message": message}})
	default:
		http.Error(w, "unexpected "+route, http.StatusNotFound)
	}
}

func (st *State) issueNode(n int) map[string]any {
	i, _ := st.Find(n)
	blockers := slices.DeleteFunc(st.allBlockers(n), func(b github.Issue) bool { return b.State != "open" })
	return issueNode(i, st.ParentOf(n), st.parentRepo(n), blockers)
}

// allBlockers is every issue GitHub records as blocking n, open or closed.
func (st *State) allBlockers(n int) []github.Issue {
	blockers := st.Others[n].Blockers
	if n == st.Issue.Number {
		blockers = st.Blockers
	}
	return slices.Concat(blockers, st.LinkedBlockers(n), st.ForeignBlockers[n])
}

func (st *State) ParentOf(n int) int {
	if st.Parents[n] != 0 {
		return st.Parents[n]
	}
	if n == st.Issue.Number {
		return st.Parent
	}
	return st.Others[n].Parent
}

func (st *State) parentRepo(n int) string {
	if repo := st.ParentRepos[n]; repo != "" {
		return repo
	}
	return "o/r"
}

// fakeRepoOf names the repository of an issue the fake serves: its
// RepositoryURL's, as a foreign blocker sets it, or o/r.
func fakeRepoOf(i github.Issue) string {
	if _, repo, ok := strings.Cut(i.RepositoryURL, "/repos/"); ok {
		return repo
	}
	return "o/r"
}

const (
	PriorityID         = 8000
	PullRequestFieldID = 8001
)

func stripFakeFieldNames(i github.Issue) github.Issue {
	i.FieldValues = slices.Clone(i.FieldValues)
	for j := range i.FieldValues {
		i.FieldValues[j].FieldName = ""
	}
	return i
}

var fakePriorityOptions = []string{"p0", "p1", "p2", "p3"}

func PriorityValue(option string) []github.IssueFieldValue {
	return []github.IssueFieldValue{{
		FieldID:   PriorityID,
		FieldName: "Priority",
		Option:    &github.SingleSelectOption{Name: option},
	}}
}

func Prioritised(i github.Issue, option string) github.Issue {
	i.FieldValues = PriorityValue(option)
	return i
}

// applyFieldValues merges the submitted values for fields this fake serves.
func (st *State) applyFieldValues(i *github.Issue, inputs []any) {
	if st.DropFieldValues {
		return
	}
	for _, input := range inputs {
		field := input.(map[string]any)
		value, ok := field["value"].(string)
		if !ok {
			continue
		}
		var fieldValue github.IssueFieldValue
		switch field["field_id"] {
		case float64(PriorityID):
			if st.OmitPriorityField || value == st.OmitPriorityOption || !slices.Contains(fakePriorityOptions, value) {
				continue
			}
			fieldValue = PriorityValue(value)[0]
		case float64(PullRequestFieldID):
			if !st.IncludePullRequestField {
				continue
			}
			fieldValue = github.IssueFieldValue{FieldID: PullRequestFieldID, FieldName: "Pull request", DataType: "text", Value: value}
		default:
			continue
		}
		i.FieldValues = slices.DeleteFunc(i.FieldValues, func(v github.IssueFieldValue) bool { return v.FieldID == fieldValue.FieldID })
		i.FieldValues = append(i.FieldValues, fieldValue)
	}
}

// issueNode renders an issue and its open blockers as GraphQL answers
// issueFields and blockerFields.
func issueNode(i github.Issue, parent int, parentRepo string, blockers []github.Issue) map[string]any {
	var parentNode any
	if parent != 0 {
		parentNode = map[string]any{"number": parent, "repository": map[string]string{"nameWithOwner": parentRepo}}
	}
	nodes := []any{}
	for _, b := range blockers {
		node := issueNode(b, 0, "", nil)
		node["repository"] = map[string]string{"nameWithOwner": fakeRepoOf(b)}
		nodes = append(nodes, node)
	}
	var typeNode any
	if i.Type != nil {
		typeNode = map[string]any{"name": i.Type.Name}
	}
	var values []map[string]any
	for _, v := range i.FieldValues {
		if v.Option != nil {
			values = append(values, map[string]any{
				"name":  v.Option.Name,
				"field": map[string]string{"fullDatabaseId": strconv.FormatInt(v.FieldID, 10), "name": v.FieldName},
			})
		}
	}
	return map[string]any{
		"issueType":                typeNode,
		"fullDatabaseId":           strconv.FormatInt(i.ID, 10),
		"milestone":                i.Milestone,
		"number":                   i.Number,
		"title":                    i.Title,
		"body":                     i.Body,
		"state":                    strings.ToUpper(i.State),
		"stateReason":              strings.ToUpper(i.StateReason),
		"subIssuesSummary":         map[string]any{"total": i.SubIssues.Total},
		"parent":                   parentNode,
		"updatedAt":                i.UpdatedAt,
		"author":                   map[string]any{"__typename": "User", "login": i.User.Login},
		"labels":                   map[string]any{"nodes": i.Labels},
		"issueFieldValues":         map[string]any{"nodes": values},
		"issueDependenciesSummary": map[string]any{"blockedBy": len(blockers)},
		"blockedBy":                map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": nodes},
	}
}

func (g GitHub) branchHead(branch string) string {
	out, _ := exec.Command("git", "-C", g.Origin, "rev-parse", "--verify", "-q", "refs/heads/"+branch).Output()
	return strings.TrimSpace(string(out))
}

func (g GitHub) pull(st *State) *github.PR {
	if st.PR == nil {
		return nil
	}
	p := *st.PR
	defaultPullRequest(&p)
	if st.TrackPR && p.State == "open" {
		p.Title = st.PRTitle
		p.Body = st.PRBody
		p.Head.SHA = g.branchHead(p.Head.Ref)
	}
	return &p
}

func defaultPullRequest(p *github.PR) {
	DefaultPRHeadRepo(p)
	if p.HTMLURL == "" {
		p.HTMLURL = fmt.Sprintf("https://github.com/o/r/pull/%d", p.Number)
	}
}

func DefaultPRHeadRepo(p *github.PR) {
	if p.Head.Repo == nil {
		p.Head.Repo = new(struct {
			FullName string `json:"full_name"`
		}{FullName: "o/r"})
	}
}

func MergeRequested(st *State) bool {
	return slices.Contains(st.Writes, "PUT pulls/70/merge")
}

// OpenPR is pull request 70, open with head as its head commit.
func OpenPR(head string, draft bool) *github.PR {
	p := &github.PR{Number: 70, State: "open", Draft: draft}
	p.Head.SHA = head
	return p
}

// Add puts an issue into the tracker, authored by kindling and open unless it
// says otherwise.
func (st *State) Add(i github.Issue) {
	if i.ID == 0 {
		i.ID = int64(i.Number) * 1000
	}
	if i.State == "" {
		i.State = "open"
	}
	if i.User.Login == "" {
		i.User.Login = "me"
	}
	if st.Others == nil {
		st.Others = map[int]OtherIssue{}
	}
	st.Others[i.Number] = OtherIssue{Issue: i}
}

// FillBlockers makes issue waiting blocked by 83 closed issues and open open
// ones, numbered from 200. GitHub keeps a link after its blocker closes, and
// counts it toward the limit.
func (st *State) FillBlockers(waiting, open int) {
	if st.Edges == nil {
		st.Edges = map[int][]int{}
	}
	if st.Others == nil {
		st.Others = map[int]OtherIssue{}
	}
	for k := range 83 + open {
		n := 200 + k
		state := "closed"
		if k >= 83 {
			state = "open"
		}
		st.Others[n] = OtherIssue{Issue: github.Issue{Number: n, ID: int64(n) * 1000, State: state, Title: fmt.Sprintf("Blocker %d", n)}}
		st.Edges[waiting] = append(st.Edges[waiting], n)
	}
}

// LabelNames returns an issue's labels, sorted.
func LabelNames(i github.Issue) []string {
	var names []string
	for _, l := range i.Labels {
		names = append(names, l.Name)
	}
	slices.Sort(names)
	return names
}

// AssertPriority fails t unless the issue's Priority field holds want, and it
// has no priority label.
func AssertPriority(t *testing.T, i github.Issue, want string) {
	t.Helper()
	if got := i.FieldOptionByID(PriorityID); got != want {
		t.Errorf("#%d Priority = %q, want %q", i.Number, got, want)
	}
	for _, l := range i.Labels {
		if strings.HasPrefix(l.Name, "priority/") {
			t.Errorf("#%d has priority label %q", i.Number, l.Name)
		}
	}
}
