package control

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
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

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/roles"
)

type ghState struct {
	RepositoryLabels map[string]string
	Issue            github.Issue
	PR               *github.PR
	OtherPRs         []github.PR
	// PRReviews are the GitHub reviews of the pull request.
	PRReviews []github.Review
	// MergedSHA is the head guard of the last merge request.
	MergedSHA       string
	NextComment     int
	RenderedWork    map[string]any
	Comments        map[int][]github.Comment
	Behind          int
	CIConclusion    string
	MergeQueueOn    bool
	Queued          bool
	Enqueued        int
	QueueAdded      time.Time
	HeadDate        time.Time
	MergeGroupRuns  []fakeMergeGroupRun
	MergeGroupReads int
	ListGraph       bool // this fixture exercises resync as well as individual reconciles
	Message         string
	// Parent and Blockers are issue 7's parent and open blockers. SubIssues
	// lists each parent's sub-issues, and Others the other issues by number,
	// with the parent and blockers each has.
	Parent    int
	Blockers  []github.Issue
	SubIssues map[int][]github.Issue
	Others    map[int]otherIssue
	Writes    []string
	// FailAt fails the write of that number, once. With Lost the write takes
	// effect and only its response is lost.
	FailAt int
	Lost   bool
	// FailOn fails the next request that is exactly it, such as "POST issues".
	FailOn string

	// Edges maps an issue's number to the numbers of the issues blocking it.
	// HideEdges accepts new links of that waiting issue into Hidden, which no
	// read shows. ForeignBlockers are blockers GitHub lists from other
	// repositories.
	Edges           map[int][]int
	HideEdges       int
	Hidden          map[int][]int
	ForeignBlockers map[int][]github.Issue
	// Parents maps an issue's number to its parent's, as a sub-issue write set
	// it. HideParent accepts writes under that parent and shows none.
	Parents     map[int]int
	ParentRepos map[int]string // overrides the repository of a GraphQL parent
	HideParent  int
	// DropType makes a PATCH leave the type unchanged, as GitHub does for a
	// sign-in without the access.
	DropType bool
	// DropFieldValues makes GitHub silently discard field values on create.
	DropFieldValues    bool
	OmitPriorityField  bool
	OmitPriorityOption string
	// RefuseFieldValues rejects a create carrying a field. FieldRateLimited
	// makes that response a rate limit instead of a validation error.
	RefuseFieldValues bool
	FieldRateLimited  bool
	StripFieldNames   bool
	FailFieldLookup   bool
	// PRBody is the body of the pull request as last created or edited.
	PRBody string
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

type fakeMergeGroupRun struct {
	ID         int64        `json:"id"`
	WorkflowID int64        `json:"workflow_id"`
	HeadBranch string       `json:"head_branch"`
	CreatedAt  time.Time    `json:"created_at"`
	Conclusion string       `json:"conclusion"`
	Jobs       []github.Job `json:"jobs"`
}

// update changes issue n, whether it is issue 7 or one of Others.
func (st *ghState) update(n int, change func(*github.Issue)) {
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

// find returns the issue numbered n with its sub-issue summary, whether read
// on its own or embedded as a blocker.
func (st *ghState) find(n int) (github.Issue, bool) {
	o, ok := st.Others[n]
	i := o.Issue
	if n == st.Issue.Number {
		i, ok = st.Issue, true
	}
	i.SubIssues.Total = max(i.SubIssues.Total, len(st.SubIssues[n]))
	return i, ok
}

// all returns every issue as the REST list shows it, issue 7 first.
func (st *ghState) all() []github.Issue {
	all := []github.Issue{st.view(st.Issue.Number)}
	for _, n := range slices.Sorted(maps.Keys(st.Others)) {
		all = append(all, st.view(n))
	}
	return all
}

// view returns issue n as REST shows it: with its parent and the count of its
// open blockers.
func (st *ghState) view(n int) github.Issue {
	i, _ := st.find(n)
	if parent := st.parentOf(n); parent != 0 && i.ParentURL == "" {
		i.ParentURL = "https://api.github.com/repos/" + st.parentRepo(n) + "/issues/" + strconv.Itoa(parent)
	}
	for _, b := range st.allBlockers(n) {
		if b.State == "open" {
			i.Dependencies.BlockedBy++
		}
	}
	return i
}

func (st *ghState) blockers(n int) []github.Issue {
	found := []github.Issue{}
	for _, b := range st.Edges[n] {
		i, _ := st.find(b)
		found = append(found, i)
	}
	return found
}

type otherIssue struct {
	Issue    github.Issue
	Parent   int
	Blockers []github.Issue
}

func loadState(path string) *ghState {
	b, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	st := &ghState{}
	if err := json.Unmarshal(b, st); err != nil {
		panic(err)
	}
	return st
}

func (st *ghState) save(path string) {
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

func (st *ghState) comment(n int, author, body string) github.Comment {
	st.NextComment++
	id := st.NextComment
	c := github.Comment{
		ID: int64(id), User: github.User{Login: author}, Body: body,
		HTMLURL:   "https://gh.test/c/" + strconv.Itoa(id),
		CreatedAt: time.Date(2026, 12, 5, 0, 0, id, 0, time.UTC),
	}
	st.Comments[n] = append(st.Comments[n], c)
	return c
}

// fakeGitHub answers kindling's GitHub requests from a state file, so
// reconcile runs against a GitHub whose writes can be observed and can fail.
type fakeGitHub struct {
	file          string
	origin        string // the repository whose branches GitHub reports
	beforeRequest func() error
}

var fakeAppKey = sync.OnceValues(func() ([]byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), nil
})

func testApp(t *testing.T) github.App {
	t.Helper()
	key, err := fakeAppKey()
	if err != nil {
		t.Fatal(err)
	}
	return github.App{ID: 12, Key: key}
}

func (g fakeGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if g.beforeRequest != nil {
		if err := g.beforeRequest(); err != nil {
			return nil, err
		}
	}
	rec := httptest.NewRecorder()
	g.serve(rec, r)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

func (g fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	st := loadState(g.file)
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
	route := strings.TrimPrefix(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "repos/o/r/")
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

	if r.Method == "GET" && st.FailOn == "GET "+route {
		st.FailOn = ""
		st.save(g.file)
		http.Error(w, "injected failure", http.StatusInternalServerError)
		return
	}
	if route == "graphql" && strings.HasPrefix(body["query"].(string), "query") {
		vars := body["variables"].(map[string]any)
		n, reading := vars["n"]
		switch {
		case vars["branch"] != nil:
			pr := g.pull(st)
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
				"isInMergeQueue": st.Queued,
				"commits":        map[string]any{"nodes": []any{map[string]any{"commit": commit}}},
				"timelineItems":  map[string]any{"nodes": events},
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"mergeQueue": queue, "pullRequest": pull}}})
		case vars["timeline"] != nil:
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"issue": st.RenderedWork}}})
		case reading: // IssueGraph
			number := int(n.(float64))
			var node map[string]any
			if _, exists := st.find(number); exists || !st.ListGraph {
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
					"fullDatabaseId": strconv.FormatInt(fakePriorityID, 10), "name": "Priority", "options": options,
				})
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"issueFields": map[string]any{"nodes": nodes}}}})
		default: // OpenIssueGraph, the resync's issue list
			if !st.ListIssues && !st.ListGraph {
				http.Error(w, "unexpected issue list", http.StatusNotFound)
				return
			}
			nodes := []map[string]any{}
			for _, i := range st.all() {
				if i.State != "open" {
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
		st.Writes = append(st.Writes, r.Method+" "+route)
		fail := len(st.Writes) == st.FailAt
		if st.FailOn == r.Method+" "+route || (st.FailOn == "close "+route && r.Method == "PATCH" && body["state"] == "closed") {
			fail, st.FailOn = true, ""
		}
		if fail && !st.Lost {
			st.save(g.file)
			http.Error(w, "injected failure", http.StatusInternalServerError)
			return
		}
		var answer any = map[string]any{}
		switch {
		case r.Method == "POST" && route == "pulls":
			st.PRBody, _ = body["body"].(string)
			if st.TrackPR {
				p := openPR(g.branchHead(body["head"].(string)), true)
				p.Head.Ref = body["head"].(string)
				if st.PR != nil {
					p.Number = st.PR.Number + 1
				}
				st.PR, answer = p, p
			}
		case r.Method == "PUT" && route == "pulls/70/merge":
			st.MergedSHA, _ = body["sha"].(string)
		case r.Method == "PATCH" && parts[0] == "pulls":
			if state, ok := body["state"].(string); ok {
				st.PR.Head.SHA = g.pull(st).Head.SHA
				st.PR.State = state
			} else {
				st.PRBody, _ = body["body"].(string)
			}
		case r.Method == "POST" && route == "issues":
			values, _ := body["issue_field_values"].([]any)
			if len(values) > 0 && st.RefuseFieldValues {
				st.save(g.file)
				if st.FieldRateLimited {
					w.Header().Set("Retry-After", "60")
					apiError(http.StatusForbidden, "secondary rate limit")
				} else {
					apiError(http.StatusUnprocessableEntity, "field value refused")
				}
				return
			}
			// Issues opened in a test are numbered from 100.
			n := 100
			for _, ok := st.find(n); ok; _, ok = st.find(n) {
				n++
			}
			i := github.Issue{
				ID: int64(n) * 1000, Number: n, State: "open", User: github.User{Login: "me"},
				Title: body["title"].(string), Body: body["body"].(string),
			}
			for _, l := range body["labels"].([]any) {
				i.Labels = append(i.Labels, github.Label{Name: l.(string)})
			}
			if typ, ok := body["type"].(string); ok {
				i.Type = &github.IssueType{Name: typ}
			}
			if !st.DropFieldValues && !st.OmitPriorityField {
				for _, value := range values {
					field := value.(map[string]any)
					option, _ := field["value"].(string)
					if field["field_id"] == float64(fakePriorityID) && slices.Contains(fakePriorityOptions, option) && option != st.OmitPriorityOption {
						i.FieldValues = fakePriorityValue(option)
					}
				}
			}
			if st.Others == nil {
				st.Others = map[int]otherIssue{}
			}
			st.Others[n] = otherIssue{Issue: i}
			// The create response may omit the field name.
			answer = stripFakeFieldNames(i)
		case r.Method == "POST" && parts[len(parts)-1] == "sub_issues":
			parent, _ := strconv.Atoi(parts[1])
			for _, i := range st.all() {
				if i.ID == int64(body["sub_issue_id"].(float64)) && st.HideParent != parent {
					if st.Parents == nil {
						st.Parents = map[int]int{}
					}
					st.Parents[i.Number] = parent
				}
			}
		case r.Method == "POST" && parts[len(parts)-1] == "blocked_by":
			n, _ := strconv.Atoi(parts[1])
			edges := &st.Edges
			if st.HideEdges == n {
				edges = &st.Hidden
			}
			if *edges == nil {
				*edges = map[int][]int{}
			}
			for _, i := range st.all() {
				if i.ID == int64(body["issue_id"].(float64)) {
					(*edges)[n] = append((*edges)[n], i.Number)
				}
			}
		case r.Method == "DELETE" && len(parts) == 5 && parts[3] == "blocked_by":
			n, _ := strconv.Atoi(parts[1])
			id, _ := strconv.ParseInt(parts[4], 10, 64)
			st.Edges[n] = slices.DeleteFunc(st.Edges[n], func(b int) bool {
				i, ok := st.find(b)
				return ok && i.ID == id
			})
		case r.Method == "PATCH" && len(parts) == 2 && parts[0] == "issues":
			n, _ := strconv.Atoi(parts[1])
			st.update(n, func(i *github.Issue) {
				if state, ok := body["state"].(string); ok {
					i.State, i.StateReason = state, body["state_reason"].(string)
				}
				if text, ok := body["body"].(string); ok {
					i.Body = text
				}
				if typ, ok := body["type"].(string); ok && !st.DropType {
					i.Type = &github.IssueType{Name: typ}
				}
			})
			answer = st.view(n)
		case route == "graphql" && strings.Contains(body["query"].(string), "enqueuePullRequest"):
			query := body["query"].(string)
			vars := body["variables"].(map[string]any)
			pr := g.pull(st)
			if !st.MergeQueueOn || st.Queued || pr == nil || pr.Draft || pr.Conflicts() ||
				vars["id"] != pr.NodeID || vars["head"] != pr.Head.SHA || !strings.Contains(query, "expectedHeadOid: $head") {
				st.save(g.file)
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
		case parts[len(parts)-1] == "labels" && parts[1] == "70":
			st.PR.Labels = append(st.PR.Labels, github.Label{Name: body["labels"].([]any)[0].(string)})
		case r.Method == "DELETE" && parts[1] == "70":
			name, _ := url.PathUnescape(parts[3])
			st.PR.Labels = slices.DeleteFunc(st.PR.Labels, func(l github.Label) bool { return l.Name == name })
		case r.Method == "POST" && parts[len(parts)-1] == "comments":
			n, _ := strconv.Atoi(parts[1])
			answer = st.comment(n, "me", body["body"].(string))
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
				st.save(g.file)
				http.Error(w, "no such comment", http.StatusNotFound)
				return
			}
		case r.Method == "POST" && parts[len(parts)-1] == "labels":
			n, _ := strconv.Atoi(parts[1])
			l := body["labels"].([]any)[0].(string)
			st.update(n, func(i *github.Issue) {
				if !i.HasLabel(l) {
					i.Labels = append(i.Labels, github.Label{Name: l})
				}
			})
		case r.Method == "DELETE":
			n, _ := strconv.Atoi(parts[1])
			l := strings.ReplaceAll(parts[len(parts)-1], "%2F", "/")
			st.update(n, func(i *github.Issue) {
				i.Labels = slices.DeleteFunc(i.Labels, func(x github.Label) bool { return x.Name == l })
			})
		}
		st.save(g.file)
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
		all := st.all()
		if r.URL.Query().Get("state") == "open" {
			all = slices.DeleteFunc(all, func(i github.Issue) bool { return i.State != "open" })
		}
		if since, err := time.Parse(time.RFC3339, r.URL.Query().Get("since")); err == nil {
			all = slices.DeleteFunc(all, func(i github.Issue) bool { return i.UpdatedAt.Before(since) })
		}
		out(all)
	case len(parts) == 2 && parts[0] == "issues":
		n, _ := strconv.Atoi(parts[1])
		if _, ok := st.find(n); !ok {
			http.Error(w, "no such issue", http.StatusNotFound)
			return
		}
		out(st.view(n))
	case len(parts) == 3 && parts[2] == "sub_issues":
		n, _ := strconv.Atoi(parts[1])
		out(append([]github.Issue{}, st.SubIssues[n]...))
	case len(parts) == 3 && parts[2] == "comments":
		n, _ := strconv.Atoi(parts[1])
		out(append([]github.Comment{}, st.Comments[n]...))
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
		for _, i := range st.all() {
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
			if prs[i].Merged && prs[i].MergedAt == nil {
				prs[i].MergedAt = new("2026-12-01T00:00:00Z")
			}
		}
		out(prs)
	case route == "pulls/70" || len(parts) == 2 && parts[0] == "pulls" && st.PR != nil && parts[1] == strconv.Itoa(st.PR.Number):
		out(g.pull(st))
	case route == "pulls/70/reviews":
		out(append([]github.Review{}, st.PRReviews...))
	case parts[0] == "compare":
		out(map[string]int{"behind_by": st.Behind})
	case route == "actions/runs" && r.URL.Query().Get("event") == "merge_group":
		st.MergeGroupReads++
		st.save(g.file)
		created, ok := strings.CutPrefix(r.URL.Query().Get("created"), ">=")
		since, err := time.Parse(time.RFC3339, created)
		if !ok || err != nil {
			http.Error(w, "invalid merge-group creation filter", http.StatusBadRequest)
			return
		}
		runs := slices.DeleteFunc(st.MergeGroupRuns, func(run fakeMergeGroupRun) bool { return run.CreatedAt.Before(since) })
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
		conclusion := st.CIConclusion
		if conclusion == "" {
			conclusion = "success"
		}
		out(map[string]any{"jobs": []github.Job{{Status: "completed", Conclusion: conclusion}}})
	case len(parts) == 4 && parts[0] == "actions" && parts[1] == "runs" && parts[3] == "jobs":
		id, _ := strconv.ParseInt(parts[2], 10, 64)
		for _, run := range st.MergeGroupRuns {
			if run.ID == id {
				out(map[string]any{"jobs": run.Jobs})
				return
			}
		}
		http.Error(w, "no such run", http.StatusNotFound)
	case len(parts) > 3 && parts[0] == "git" && parts[1] == "ref":
		ref := "refs/" + strings.Join(parts[2:], "/")
		sha, err := exec.Command("git", "-C", g.origin, "rev-parse", "--verify", "-q", ref).Output()
		if err != nil {
			http.Error(w, "no such ref", http.StatusNotFound)
			return
		}
		out(map[string]any{"object": map[string]string{"sha": strings.TrimSpace(string(sha))}})
	case parts[0] == "commits":
		out(map[string]any{"sha": st.MainSHA, "commit": map[string]string{"message": st.Message}})
	default:
		http.Error(w, "unexpected "+route, http.StatusNotFound)
	}
}

func (st *ghState) issueNode(n int) map[string]any {
	i, _ := st.find(n)
	blockers := slices.DeleteFunc(st.allBlockers(n), func(b github.Issue) bool { return b.State != "open" })
	return issueNode(i, st.parentOf(n), st.parentRepo(n), blockers)
}

// allBlockers is every issue GitHub records as blocking n, open or closed.
func (st *ghState) allBlockers(n int) []github.Issue {
	blockers := st.Others[n].Blockers
	if n == st.Issue.Number {
		blockers = st.Blockers
	}
	return slices.Concat(blockers, st.blockers(n), st.ForeignBlockers[n])
}

func (st *ghState) parentOf(n int) int {
	if st.Parents[n] != 0 {
		return st.Parents[n]
	}
	if n == st.Issue.Number {
		return st.Parent
	}
	return st.Others[n].Parent
}

func (st *ghState) parentRepo(n int) string {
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

const fakePriorityID = 8000

func stripFakeFieldNames(i github.Issue) github.Issue {
	i.FieldValues = slices.Clone(i.FieldValues)
	for j := range i.FieldValues {
		i.FieldValues[j].FieldName = ""
	}
	return i
}

var fakePriorityOptions = []string{"p0", "p1", "p2", "p3"}

func fakePriorityValue(option string) []github.IssueFieldValue {
	return []github.IssueFieldValue{{
		FieldID: fakePriorityID, FieldName: "Priority", Option: &github.SingleSelectOption{Name: option},
	}}
}

func prioritised(i github.Issue, option string) github.Issue {
	i.FieldValues = fakePriorityValue(option)
	return i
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
		"issueType":      typeNode,
		"fullDatabaseId": strconv.FormatInt(i.ID, 10), "number": i.Number, "title": i.Title, "body": i.Body,
		"state": strings.ToUpper(i.State), "stateReason": strings.ToUpper(i.StateReason),
		"subIssuesSummary": map[string]any{"total": i.SubIssues.Total}, "parent": parentNode, "updatedAt": i.UpdatedAt,
		"author":                   map[string]any{"__typename": "User", "login": i.User.Login},
		"labels":                   map[string]any{"nodes": i.Labels},
		"issueFieldValues":         map[string]any{"nodes": values},
		"issueDependenciesSummary": map[string]any{"blockedBy": len(blockers)},
		"blockedBy":                map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": nodes},
	}
}

func (g fakeGitHub) branchHead(branch string) string {
	out, _ := exec.Command("git", "-C", g.origin, "rev-parse", "--verify", "-q", "refs/heads/"+branch).Output()
	return strings.TrimSpace(string(out))
}

func (g fakeGitHub) pull(st *ghState) *github.PR {
	if st.PR == nil || !st.TrackPR || st.PR.State != "open" {
		return st.PR
	}
	p := *st.PR
	p.Body = st.PRBody
	p.Head.SHA = g.branchHead(p.Head.Ref)
	return &p
}

type fixture struct {
	t    *testing.T
	s    *Kindling
	repo *gitRepo
	file string
}

func newFixture(t *testing.T, labels ...string) *fixture {
	t.Helper()
	repo := newGitRepo(t)
	f := &fixture{t: t, repo: repo, file: filepath.Join(t.TempDir(), "state.json")}
	(&ghState{Issue: openIssue(labels...), Comments: map[int][]github.Comment{}}).save(f.file)
	gh, err := github.New("o/r", testApp(t), fakeGitHub{file: f.file, origin: repo.origin}, nil)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Repo: "o/r", StateDir: repo.ws.root, Limits: testLimits,
		GitHub: config.GitHub{Trusted: []string{"a", "b"}},
		Self:   config.Self{Paths: []string{"kindling/"}},
		// The implementer's result schema and decoding derive from its template.
		Templates: map[string]*roles.Template{
			config.RoleImplementer:   implementerTemplate(t),
			config.RoleReviewer:      reviewerTemplate,
			config.RoleRiskyReviewer: reviewerTemplate,
			config.RoleChecker:       checkerTemplate,
		},
	}
	f.s = New(cfg, gh, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, _, err := f.s.store.create("o/r"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.s.store.close() })
	f.s.ws, f.s.self, f.s.defaultBranch = repo.ws, "me", "main"
	f.s.ws.token = gh.Token
	f.s.trusted = cfg.GitHub.Trusted
	f.s.authors = admittedAuthors(f.s.self, f.s.trusted)
	// cfg.Slots is 0, so no slot is ever free and no job that needs one starts.

	// Whatever a test does, kindling never removes the maintainer's label.
	t.Cleanup(func() {
		for _, w := range f.state().Writes {
			request, _ := url.PathUnescape(w)
			if strings.HasPrefix(request, "DELETE ") && strings.HasSuffix(request, "/labels/"+labelActionNeeded) {
				t.Errorf("kindling removed %s: %s", labelActionNeeded, w)
			}
		}
	})
	// A resync that a step started must end before the state file goes.
	t.Cleanup(f.s.jobs.Wait)
	return f
}

func (f *fixture) state() *ghState { return loadState(f.file) }

func (f *fixture) edit(change func(*ghState)) {
	st := f.state()
	change(st)
	st.save(f.file)
}

func (f *fixture) reconcile() error { return f.s.reconcile(context.Background(), 7) }

func (f *fixture) must() {
	f.t.Helper()
	if err := f.reconcile(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) next() action {
	f.t.Helper()
	o, err := f.s.observe(context.Background(), 7)
	if err != nil {
		f.t.Fatal(err)
	}
	return derive(o, f.s.config().Limits)
}

func (f *fixture) seed(edit func(*issueDocument)) {
	f.t.Helper()
	if err := f.s.store.edit(7, edit); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) document() issueDocument {
	f.t.Helper()
	d, err := f.s.store.load(7)
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

func (f *fixture) record(attempts ...Attempt) {
	f.t.Helper()
	f.seed(func(d *issueDocument) { d.Ledger.Attempts = attempts })
}

func (f *fixture) ledger() []Attempt {
	f.t.Helper()
	return f.document().Ledger.Attempts
}

func (f *fixture) statements() []string {
	var found []string
	for _, c := range f.state().Comments[7] {
		if strings.Contains(c.Body, markerPrefix(kindStatement)) {
			found = append(found, c.Body)
		}
	}
	return found
}

func (f *fixture) labels() []string {
	var ls []string
	for _, l := range f.state().Issue.Labels {
		ls = append(ls, l.Name)
	}
	return ls
}

func (f *fixture) prLabels() []string {
	var ls []string
	for _, l := range f.state().PR.Labels {
		ls = append(ls, l.Name)
	}
	return ls
}

func (f *fixture) pointers() []github.Comment {
	return slices.DeleteFunc(f.state().Comments[70], func(c github.Comment) bool {
		return !strings.Contains(c.Body, markerPrefix(kindPointer))
	})
}

func (f *fixture) removePRLabel(name string) {
	f.edit(func(st *ghState) {
		st.PR.Labels = slices.DeleteFunc(st.PR.Labels, func(l github.Label) bool { return l.Name == name })
	})
}

func (f *fixture) addOpenPR() {
	f.t.Helper()
	head := f.repo.run(f.repo.origin, "rev-parse", "main")
	f.edit(func(st *ghState) {
		st.PR = openPR(head, true)
		st.PR.Head.Ref = branchName(7)
	})
}

func (f *fixture) closePR() {
	f.edit(func(st *ghState) { st.PR.State = "closed" })
}

func (f *fixture) removeLabel(name string) {
	f.edit(func(st *ghState) {
		st.Issue.Labels = slices.DeleteFunc(st.Issue.Labels, func(l github.Label) bool { return l.Name == name })
	})
}

func (f *fixture) outcomes() string {
	var o []string
	for _, a := range f.ledger() {
		o = append(o, a.Outcome)
	}
	return strings.Join(o, " ")
}

// approvedPR gives the issue an open, approved and green pull request whose
// head changes the default branch as edit does.
func (f *fixture) approvedPR(edit func(dir string)) string {
	f.t.Helper()
	r := f.repo
	r.commit("main", map[string]string{"kindling/main.go": "package main\n\nfunc main() {}\n"}, "kindling")
	r.run(r.origin, "checkout", "-q", "-b", "kindling/issue-7")
	edit(r.origin)
	r.run(r.origin, "add", "-A")
	r.run(r.origin, "commit", "-q", "-m", "change")
	head := r.run(r.origin, "rev-parse", "HEAD")
	r.run(r.origin, "checkout", "-q", "main")

	f.edit(func(st *ghState) {
		pr := openPR(head, true)
		pr.Head.Ref = "kindling/issue-7"
		st.PR = pr
		st.Message = "Change it\n\nKindling-Refs: #7\n"
	})
	f.approve(head)
	f.record(impl(outcomeDone, head, 1))
	return head
}

func (f *fixture) approve(head string) {
	f.t.Helper()
	f.postReview(head)
}

func (f *fixture) clearReviews() {
	f.seed(func(d *issueDocument) {
		delete(d.PullRequests, 70)
	})
	f.edit(func(st *ghState) { delete(st.Comments, 70) })
}

// requests returns the comments asking the maintainer to merge.
func (f *fixture) requests() []string {
	var found []string
	for _, c := range f.state().Comments[70] {
		if strings.Contains(c.Body, markerPrefix(kindReady)) {
			found = append(found, c.Body)
		}
	}
	return found
}

func (f *fixture) prLabelled() bool { return f.state().PR.HasLabel(labelMaintainerMerge) }

func write(t *testing.T, name string) func(string) {
	return func(dir string) {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func merged(st *ghState) bool {
	return slices.Contains(st.Writes, "PUT pulls/70/merge")
}

func TestKindlingAsksTheMaintainerToApproveItself(t *testing.T) {
	for name, tt := range map[string]struct {
		title string
		edit  func(*testing.T) func(string)
		path  string // the kindling path touched, or "" when kindling merges
	}{
		"role instructions": {"docs", func(t *testing.T) func(string) { return write(t, "kindling/roles/implementer.md") }, "kindling/roles/implementer.md"},
		"example config":    {"docs", func(t *testing.T) func(string) { return write(t, "kindling/kindling.example.toml") }, "kindling/kindling.example.toml"},
		"among other files": {"docs", func(t *testing.T) func(string) {
			return func(dir string) { write(t, "docs/a.md")(dir); write(t, "kindling/main.go")(dir) }
		}, "kindling/main.go"},
		"moved out": {"docs", func(t *testing.T) func(string) {
			return func(dir string) {
				if err := os.Rename(filepath.Join(dir, "kindling/main.go"), filepath.Join(dir, "main.go")); err != nil {
					t.Fatal(err)
				}
			}
		}, "kindling/main.go"},
		"deleted": {"docs", func(t *testing.T) func(string) {
			return func(dir string) { _ = os.Remove(filepath.Join(dir, "kindling/main.go")) }
		}, "kindling/main.go"},
		"about kindling, changes none": {"Fix kindling", func(t *testing.T) func(string) { return write(t, "docs/kindling/notes.md") }, ""},
		"similar name":                 {"docs", func(t *testing.T) func(string) { return write(t, "kindling-notes/a.md") }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.edit(func(st *ghState) { st.Issue.Title = tt.title })
			f.approvedPR(tt.edit(t))
			f.must()
			st := f.state()
			if tt.path == "" {
				if !merged(st) || f.prLabelled() || len(f.requests()) != 0 {
					t.Fatalf("writes = %q", st.Writes)
				}
				return
			}
			if merged(st) || !f.prLabelled() || st.Issue.HasLabel(labelActionNeeded) || len(f.requests()) != 1 {
				t.Fatalf("writes = %q", st.Writes)
			}
			for _, want := range []string{"`" + tt.path + "`", "approving review", "gh pr merge 70 --repo o/r --squash", "closes #7", "rebuild"} {
				if !strings.Contains(f.requests()[0], want) {
					t.Errorf("request lacks %q:\n%s", want, f.requests()[0])
				}
			}
			if st.PR.Draft || !slices.Contains(st.Writes, "POST graphql") {
				t.Errorf("left in draft: %q", st.Writes)
			}
		})
	}
}

// With maintainer_merges off, config leaves no path as kindling's, and a change
// to kindling merges like any other.
func TestKindlingMergesItselfWithoutSelfPaths(t *testing.T) {
	f := newFixture(t)
	f.s.config().Self = config.Self{}
	f.approvedPR(write(t, "kindling/main.go"))

	f.must()

	if st := f.state(); !merged(st) || f.prLabelled() || len(f.requests()) != 0 {
		t.Fatalf("writes = %q", st.Writes)
	}
}

func TestWaitingForTheMaintainersMerge(t *testing.T) {
	waiting := func(t *testing.T) (*fixture, string) {
		f := newFixture(t)
		head := f.approvedPR(write(t, "kindling/main.go"))
		f.must()
		return f, head
	}
	t.Run("removing the label makes nothing mergeable", func(t *testing.T) {
		f, _ := waiting(t)
		f.edit(func(st *ghState) { st.PR.Labels = nil })
		f.must()
		f.must()
		if merged(f.state()) || !f.prLabelled() || len(f.requests()) != 1 {
			t.Errorf("writes = %q", f.state().Writes)
		}
	})
	t.Run("a pull request that stops changing kindling loses the label", func(t *testing.T) {
		f := newFixture(t)
		f.approvedPR(write(t, "docs/a.md"))
		f.edit(func(st *ghState) { st.PR.Labels = []github.Label{{Name: labelMaintainerMerge}} })
		f.must()
		if f.prLabelled() {
			t.Error("label kept")
		}
	})
	t.Run("it is still rebased when behind", func(t *testing.T) {
		f, _ := waiting(t)
		f.edit(func(st *ghState) { st.Behind = 1 })
		if got := f.next(); got.kind != actRebase {
			t.Errorf("next = %v (%s)", got.kind, got.reason)
		}
	})
	t.Run("a rebased head is not asked about again", func(t *testing.T) {
		f, head := waiting(t)
		r := f.repo
		r.run(r.origin, "checkout", "-q", "kindling/issue-7")
		r.run(r.origin, "commit", "-q", "--amend", "-m", "rebased")
		rebased := r.run(r.origin, "rev-parse", "HEAD")
		r.run(r.origin, "checkout", "-q", "main")
		f.edit(func(st *ghState) { st.PR.Head.SHA = rebased; st.Comments[7] = nil })
		f.record(impl(outcomeDone, head, 1), Attempt{Role: "kindling", Outcome: outcomeRebased, From: head, Head: rebased})
		f.approve(rebased)
		f.must()
		if got := f.next(); got.kind != actWait || len(f.requests()) != 1 {
			t.Errorf("next = %v, %d requests", got.kind, len(f.requests()))
		}

		// A head the author changed is a new thing to read.
		again := impl(outcomeDone, rebased, 1)
		again.Started = time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
		f.edit(func(st *ghState) { st.Comments[7] = nil })
		f.record(again)
		f.must()
		if len(f.requests()) != 2 {
			t.Errorf("%d requests after the author changed the head", len(f.requests()))
		}
	})
	for name, tt := range map[string]struct {
		author string
		old    bool
		want   actionKind
	}{
		"a comment since the request is a change request": {"me", false, actImplement},
		"an outsider's comment is not":                    {"someone", false, actWait},
		"an earlier comment is not":                       {"me", true, actWait},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := waiting(t)
			f.edit(func(st *ghState) {
				st.comment(70, tt.author, "please rename it")
				if tt.old {
					st.Comments[70][len(st.Comments[70])-1].CreatedAt = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
				}
			})
			if got := f.next(); got.kind != tt.want {
				t.Errorf("next = %v (%s), want %v", got.kind, got.reason, tt.want)
			}
		})
	}
}

// A failure at any write of asking, whether or not it took effect, ends in the
// label, one request and no merge.
func TestAskingToMergeRepeats(t *testing.T) {
	for at := 1; at <= 3; at++ {
		for _, lost := range []bool{false, true} {
			t.Run(strconv.Itoa(at)+" lost="+strconv.FormatBool(lost), func(t *testing.T) {
				f := newFixture(t)
				f.approvedPR(write(t, "kindling/main.go"))
				f.edit(func(st *ghState) {
					// Keep fault injection on the three writes required for approval.
					st.PR.Labels = append(st.PR.Labels, github.Label{Name: "kindling/status/Needs approval"})
					st.FailAt, st.Lost = len(st.Writes)+at, lost
				})
				if err := f.reconcile(); err == nil {
					t.Fatalf("write %d did not fail: %q", at, f.state().Writes)
				}
				f.must()
				f.must()
				if merged(f.state()) || !f.prLabelled() || len(f.requests()) != 1 {
					t.Errorf("%d requests, writes %q", len(f.requests()), f.state().Writes)
				}
			})
		}
	}
}

// Reject posting a pointer before the statement has a URL, reposting comments
// after a lost response, or skipping the PR label once the issue has it.
func TestHandOverRepeats(t *testing.T) {
	writes := []string{
		"POST issues/7/comments",
		"POST issues/70/comments",
		"POST issues/7/labels",
		"POST issues/70/labels",
		"POST issues/7/comments", // ledger display
	}
	for at := 1; at <= len(writes); at++ {
		for _, lost := range []bool{false, true} {
			t.Run(strconv.Itoa(at)+" lost="+strconv.FormatBool(lost), func(t *testing.T) {
				f := newFixture(t)
				f.initStore()
				f.addOpenPR()
				f.record(impl(outcomeFailed, "", 1), impl(outcomeFailed, "", 1))
				f.edit(func(st *ghState) { st.FailAt, st.Lost = at, lost })
				if err := f.reconcile(); err == nil {
					t.Fatalf("write %d did not fail: %q", at, f.state().Writes)
				}
				doc := f.document()
				if at < len(writes) && (!doc.Ledger.raised() || doc.Ledger.last().PR != 70) {
					t.Fatalf("interrupted handoff has last entry %+v, want raised with PR #70", doc.Ledger.last())
				}
				if len(doc.Statements) != 1 {
					t.Fatalf("interrupted handoff stored %d statements", len(doc.Statements))
				}
				original := doc.Statements[0].Display.text()
				if got := f.state().Writes; !slices.Equal(got, writes[:at]) {
					t.Fatalf("writes before recovery = %q, want %q", got, writes[:at])
				}

				f.reopenStore()
				f.must()
				f.must()
				if !slices.Equal(f.statements(), []string{original}) ||
					!strings.Contains(original, "**Then** remove the `kindling/action-needed` label from this issue and from #70.") ||
					!slices.Equal(f.labels(), []string{labelActionNeeded}) ||
					!slices.Equal(f.prLabels(), []string{labelActionNeeded}) || f.outcomes() != "failed failed escalated" {
					t.Fatalf("statements %q, issue labels %q, PR labels %q, ledger %q", f.statements(), f.labels(), f.prLabels(), f.outcomes())
				}
				hold := f.ledger()[2]
				statement := f.state().Comments[7][0]
				if hold.PR != 70 || hold.Statement.Cause != causeHarness || hold.Statement.URL != statement.HTMLURL {
					t.Errorf("recorded hold for PR %d with statement %+v, want PR #70 and %s", hold.PR, hold.Statement, statement.HTMLURL)
				}
				pointers := f.pointers()
				if len(pointers) != 1 || !strings.HasPrefix(pointers[0].Body, "## Action needed on #7: the harness keeps failing\n") ||
					!strings.Contains(pointers[0].Body, "[the statement on #7]("+statement.HTMLURL+")") ||
					!strings.Contains(pointers[0].Body, keyMarker(kindPointer, timeKey(hold.Statement.Raised))) {
					t.Errorf("pointers = %+v, want one pointing to %s", pointers, statement.HTMLURL)
				}
				expected := slices.Clone(writes)
				if !lost {
					expected = slices.Insert(expected, at, writes[at-1])
				}
				if got := f.state().Writes; !slices.Equal(got, expected) {
					t.Errorf("completed writes = %q, want %q", got, expected)
				}
			})
		}
	}
}

// Reject releasing the hold while either object still carries the label.
func TestHoldReleaseRequiresBothLabelsRemoved(t *testing.T) {
	for _, issueFirst := range []bool{true, false} {
		t.Run("issue first="+strconv.FormatBool(issueFirst), func(t *testing.T) {
			f := newFixture(t)
			f.addOpenPR()
			f.record(impl(outcomeFailed, "", 1), impl(outcomeFailed, "", 1))
			f.must()

			removeIssue := func() { f.removeLabel(labelActionNeeded) }
			removePR := func() { f.removePRLabel(labelActionNeeded) }
			first, second := removeIssue, removePR
			if !issueFirst {
				first, second = second, first
			}
			first()
			f.must()
			if f.outcomes() != "failed failed escalated" || f.next().kind != actNone {
				t.Fatalf("removing one label changed the hold: %q", f.outcomes())
			}
			second()
			f.must()
			failures, _ := f.document().Ledger.trailingHarnessFailures()
			if f.outcomes() != "failed failed escalated released" || failures != 0 {
				t.Errorf("removing both labels did not grant a fresh allowance: %q", f.outcomes())
			}
		})
	}
}

// Reject copying a manual hold onto the issue or holding on a closed PR.
func TestHandAppliedPullRequestHold(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run("closed="+strconv.FormatBool(closed), func(t *testing.T) {
			f := newFixture(t)
			f.addOpenPR()
			f.edit(func(st *ghState) { st.PR.Labels = []github.Label{{Name: labelActionNeeded}} })
			if closed {
				f.closePR()
				if act := f.next(); act.kind != actPlan {
					t.Fatalf("closed PR yielded %v, want plan", act.kind)
				}
				f.must()
				if f.outcomes() != "" {
					t.Errorf("closed PR produced ledger %q", f.outcomes())
				}
			} else {
				f.must()
				if f.outcomes() != "escalated" || f.ledger()[0].Statement.Cause != causeManual || f.next().kind != actNone {
					t.Errorf("open PR did not record a manual hold: ledger %q", f.outcomes())
				}
			}
			if len(f.statements()) != 0 || len(f.pointers()) != 0 || len(f.labels()) != 0 ||
				f.writes("POST issues/7/labels") != 0 || f.writes("POST issues/70/labels") != 0 {
				t.Errorf("manual label produced writes %q", f.state().Writes)
			}
		})
	}
}

func TestHandAppliedHold(t *testing.T) {
	f := newFixture(t, labelActionNeeded)
	f.must()
	before := len(f.state().Writes)
	f.must()
	if f.outcomes() != "escalated" || f.ledger()[0].Statement.Cause != causeManual || len(f.statements()) != 0 || len(f.state().Writes) != before {
		t.Fatalf("ledger %q, writes %q", f.outcomes(), f.state().Writes)
	}
	f.removeLabel(labelActionNeeded)
	f.must()
	if f.outcomes() != "escalated released" || f.next().kind != actPlan {
		t.Errorf("ledger %q, next %v", f.outcomes(), f.next().kind)
	}
}

func TestRefusedDecisionReturnsToTriage(t *testing.T) {
	// A missing issue must not cause repeated lookups, and a transitive cycle
	// must be refused before writing the link.
	for _, tc := range []struct {
		name, problem string
		limit         int
	}{
		{"closed", "#9 is not an open issue", 2},
		{"closed with triage spent", "#9 is not an open issue", 1},
		{"missing", "#9 does not exist", 2},
		{"transitive cycle", "it would close a cycle", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t)
			f.s.config().Limits.Triages = tc.limit
			switch tc.name {
			case "closed", "closed with triage spent":
				f.add(github.Issue{Number: 9, State: "closed"})
			case "transitive cycle":
				f.add(github.Issue{Number: 8})
				f.add(github.Issue{Number: 9})
				f.edit(func(st *ghState) { st.Edges = map[int][]int{9: {8}, 8: {7}} })
			}
			f.record(
				Attempt{
					Role: config.RoleImplementer, Outcome: outcomeStopped, Detail: "cannot finish linking leases",
					Need: &Need{Kind: needPrerequisite, Summary: "cannot finish linking leases"},
				},
				Attempt{Role: config.RoleTriager, Outcome: outcomeDone, Triage: &Triage{Action: triageExisting, Issue: 9, Reason: "another issue settles it"}},
			)
			f.must()

			if f.outcomes() != "stopped done refused" || len(f.statements()) != 0 || len(f.labels()) != 0 || len(f.state().Edges[7]) != 0 {
				t.Fatalf("ledger %q, labels %q, statements %q, edges %v", f.outcomes(), f.labels(), f.statements(), f.state().Edges)
			}
			next := f.next()
			if next.kind != actTriage || next.final != (tc.limit == 1) ||
				!strings.Contains(next.reason, "cannot finish linking leases") ||
				!strings.Contains(next.reason, "Kindling could not carry out the previous decision (existing):") ||
				!strings.Contains(next.reason, tc.problem) {
				t.Errorf("next = %+v, want triage with the refusal, final = %v", next, tc.limit == 1)
			}
			if f.s.queue.len() != 1 {
				t.Error("refusal did not queue the issue for triage")
			}
		})
	}
}

func TestStatementKeepsEveryPart(t *testing.T) {
	long := func(c string) string { return strings.Repeat(c, 3000) + "end" + c }
	st := Statement{Summary: long("s"), Blocks: long("b"), Why: long("w"), Do: long("d"), Cause: causeNeed, Category: "access"}
	body := renderStatement(st, Attempt{}, nil, 0, long("e"))
	for _, c := range []string{"s", "b", "w", "d", "e"} {
		if !strings.Contains(body, long(c)) {
			t.Errorf("part %q was cut", c)
		}
	}
}

func TestLedgerShowsNoProse(t *testing.T) {
	body := renderLedger(Ledger{Attempts: []Attempt{
		{Role: config.RoleImplementer, Outcome: outcomeStopped, Detail: "a long question", Need: &Need{Kind: needPrerequisite, Summary: "a long question", What: "a long question"}},
		{Role: "kindling", Outcome: outcomeEscalated, Statement: &Statement{URL: "https://gh.test/c/1"}},
	}})
	table, _, _ := strings.Cut(body, "<!--")
	if strings.Contains(table, "a long question") || !strings.Contains(table, "| escalated | [statement](https://gh.test/c/1) |") {
		t.Errorf("table:\n%s", table)
	}
}
