package control

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type ghState struct {
	Issue        github.Issue
	PR           *github.PR
	OtherPRs     []github.PR
	NextComment  int
	RenderedWork map[string]any
	Comments     map[int][]github.Comment
	Behind       int
	CIConclusion string
	ListGraph    bool // this fixture exercises resync as well as individual reconciles
	Message      string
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
	parent := st.Parents[n]
	switch {
	case parent == 0 && n == st.Issue.Number:
		parent = st.Parent
	case parent == 0:
		parent = st.Others[n].Parent
	}
	if parent != 0 && i.ParentURL == "" {
		i.ParentURL = "https://api.github.com/repos/o/r/issues/" + strconv.Itoa(parent)
	}
	for _, b := range st.blockers(n) {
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
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	// The escaped path keeps a label's slash inside its segment.
	route := strings.TrimPrefix(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "repos/o/r/")
	parts := strings.Split(route, "/")

	if r.Method == "GET" && st.FailOn == "GET "+route {
		st.FailOn = ""
		st.save(g.file)
		http.Error(w, "injected failure", http.StatusInternalServerError)
		return
	}
	if route == "graphql" && strings.HasPrefix(body["query"].(string), "query") {
		vars := body["variables"].(map[string]any)
		_, observing := vars["ref"]
		n, reading := vars["n"]
		switch {
		case observing:
			out(map[string]any{"data": g.observe(st, vars)})
		case vars["timeline"] != nil:
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"issue": st.RenderedWork}}})
		case reading: // IssueGraph
			number := int(n.(float64))
			var node map[string]any
			if _, exists := st.find(number); exists || !st.ListGraph {
				node = st.issueNode(number)
			}
			out(map[string]any{"data": map[string]any{"repository": map[string]any{"issue": node}}})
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
		case r.Method == "PATCH" && parts[0] == "pulls":
			if state, ok := body["state"].(string); ok {
				st.PR.Head.SHA = g.pull(st).Head.SHA
				st.PR.State = state
			} else {
				st.PRBody, _ = body["body"].(string)
			}
		case r.Method == "POST" && route == "issues":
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
			if st.Others == nil {
				st.Others = map[int]otherIssue{}
			}
			st.Others[n] = otherIssue{Issue: i}
			answer = i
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
		case route == "graphql":
			st.PR.Draft = false
		case parts[len(parts)-1] == "labels" && parts[1] == "70":
			st.PR.Labels = append(st.PR.Labels, github.Label{Name: body["labels"].([]any)[0].(string)})
		case r.Method == "DELETE" && parts[1] == "70":
			st.PR.Labels = nil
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
	case route == "user":
		out(github.User{Login: "me"})
	case route == "issues":
		all := st.all()
		if r.URL.Query().Get("state") == "open" {
			all = slices.DeleteFunc(all, func(i github.Issue) bool { return i.State != "open" })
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
		out(append(st.blockers(n), st.ForeignBlockers[n]...))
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
		if r.URL.Query().Get("state") == "open" {
			prs = slices.DeleteFunc(prs, func(pr github.PR) bool { return pr.State != "open" })
		}
		if p := g.pull(st); p != nil && (!st.TrackPR || r.URL.Query().Get("state") != "open" || p.State == "open") {
			prs = append(prs, *p)
		}
		if head := r.URL.Query().Get("head"); head != "" {
			prs = slices.DeleteFunc(prs, func(pr github.PR) bool { return "o:"+pr.Head.Ref != head })
		}
		out(prs)
	case route == "pulls/70" || len(parts) == 2 && parts[0] == "pulls" && st.PR != nil && parts[1] == strconv.Itoa(st.PR.Number):
		out(g.pull(st))
	case parts[0] == "compare":
		out(map[string]int{"behind_by": st.Behind})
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
	case parts[0] == "commits":
		out(map[string]any{"sha": st.MainSHA, "commit": map[string]string{"message": st.Message}})
	default:
		http.Error(w, "unexpected "+route, http.StatusNotFound)
	}
}

func (st *ghState) issueNode(n int) map[string]any {
	i, _ := st.find(n)
	other := st.Others[n]
	parent, blockers := other.Parent, other.Blockers
	if n == st.Issue.Number {
		parent, blockers = st.Parent, st.Blockers
	}
	if st.Parents[n] != 0 {
		parent = st.Parents[n]
	}
	blockers = slices.Concat(blockers, st.blockers(n))
	if st.ListGraph {
		blockers = slices.Concat(blockers, st.ForeignBlockers[n])
	}
	blockers = slices.DeleteFunc(blockers, func(b github.Issue) bool { return b.State != "open" })
	parentRepo := st.ParentRepos[n]
	if parentRepo == "" {
		parentRepo = "o/r"
	}
	return issueNode(i, parent, parentRepo, blockers)
}

// fakeRepoOf names the repository of an issue the fake serves: its
// RepositoryURL's, as a foreign blocker sets it, or o/r.
func fakeRepoOf(i github.Issue) string {
	if _, repo, ok := strings.Cut(i.RepositoryURL, "/repos/"); ok {
		return repo
	}
	return "o/r"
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
	return map[string]any{
		"issueType":      typeNode,
		"fullDatabaseId": strconv.FormatInt(i.ID, 10), "number": i.Number, "title": i.Title, "body": i.Body,
		"state": strings.ToUpper(i.State), "stateReason": strings.ToUpper(i.StateReason),
		"subIssuesSummary": map[string]any{"total": i.SubIssues.Total}, "parent": parentNode, "updatedAt": i.UpdatedAt,
		"author":                   map[string]any{"__typename": "User", "login": i.User.Login},
		"labels":                   map[string]any{"nodes": i.Labels},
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

// observe answers github.Client.Observe's query in GraphQL's terms.
func (g fakeGitHub) observe(st *ghState, vars map[string]any) map[string]any {
	actor := func(login string) map[string]any { return map[string]any{"__typename": "User", "login": login} }
	comments := func(n int) map[string]any {
		nodes := []map[string]any{}
		for _, c := range st.Comments[n] {
			nodes = append(nodes, map[string]any{
				"fullDatabaseId": strconv.FormatInt(c.ID, 10), "author": actor(c.User.Login),
				"body": c.Body, "url": c.HTMLURL, "createdAt": c.CreatedAt,
			})
		}
		return map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": nodes}
	}
	labels := func(ls []github.Label) map[string]any { return map[string]any{"nodes": ls} }

	n := int(vars["n"].(float64))
	i, _ := st.find(n)
	issue := st.issueNode(n)
	issue["body"], issue["comments"] = i.Body, comments(n)
	repo := map[string]any{"issue": issue, "ref": nil}
	cmd := exec.Command("git", "-C", g.origin, "rev-parse", "--verify", "-q", vars["ref"].(string))
	if out, err := cmd.Output(); err == nil {
		repo["ref"] = map[string]any{"target": map[string]any{"oid": strings.TrimSpace(string(out))}}
	}
	prs := []map[string]any{}
	if p := g.pull(st); p != nil && p.Head.Ref == vars["branch"] {
		state := strings.ToUpper(p.State)
		if p.Merged {
			state = "MERGED"
		}
		mergeable := "UNKNOWN"
		if p.Mergeable != nil {
			mergeable = map[bool]string{true: "MERGEABLE", false: "CONFLICTING"}[*p.Mergeable]
		}
		prs = append(prs, map[string]any{
			"number": p.Number, "id": "PR_70", "body": p.Body, "state": state, "isDraft": p.Draft, "merged": p.Merged,
			"mergedAt": p.MergedAt, "headRefName": p.Head.Ref, "headRefOid": p.Head.SHA, "url": p.HTMLURL,
			"mergeable": mergeable, "mergeStateStatus": strings.ToUpper(p.MergeableState),
			"headRepositoryOwner": map[string]any{"login": "o"}, "labels": labels(p.Labels), "comments": comments(p.Number),
		})
	}
	repo["pullRequests"] = map[string]any{"nodes": prs}
	return map[string]any{"repository": repo}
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
	// The client reads its sign-in from gh's configuration; keep the
	// maintainer's out of the test.
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	t.Setenv("GH_HOST", "")
	t.Setenv("GH_TOKEN", "test")
	gh, err := github.New("o/r", fakeGitHub{file: f.file, origin: repo.origin}, nil)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Repo: "o/r", StateDir: repo.ws.root, Limits: testLimits, Self: config.Self{Paths: []string{"kindling/"}}}
	f.s = New(cfg, gh, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := os.MkdirAll(f.s.store.issuesPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	f.s.ws, f.s.self, f.s.authors, f.s.defaultBranch = repo.ws, "me", []string{"me"}, "main"
	// cfg.Slots is 0, so no slot is ever free and no job that needs one starts.

	// Whatever a test does, kindling never removes the maintainer's label.
	t.Cleanup(func() {
		for _, w := range f.state().Writes {
			if strings.HasPrefix(w, "DELETE") && strings.HasSuffix(w, labelActionNeeded) {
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
	return derive(o, f.s.cfg.Limits)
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

func TestOnlyTheMaintainerMergesKindling(t *testing.T) {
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
			for _, want := range []string{"`" + tt.path + "`", "gh pr merge 70 --repo o/r --squash", "closes #7", "rebuild"} {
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
	f.s.cfg.Self = config.Self{}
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
				f.edit(func(st *ghState) { st.FailAt, st.Lost = len(st.Writes)+at, lost })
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

// An interrupted handoff must resume the recorded statement. Treating it as
// already held would skip the label, while retrying writes after their lost
// responses would duplicate the statement or the label request.
func TestHandOverRepeats(t *testing.T) {
	for at := 1; at <= 3; at++ {
		for _, lost := range []bool{false, true} {
			t.Run(strconv.Itoa(at)+" lost="+strconv.FormatBool(lost), func(t *testing.T) {
				f := newFixture(t)
				f.initStore()
				f.record(impl(outcomeFailed, "", 1), impl(outcomeFailed, "", 1))
				f.edit(func(st *ghState) { st.FailAt, st.Lost = at, lost })
				if err := f.reconcile(); err == nil {
					t.Fatalf("write %d did not fail: %q", at, f.state().Writes)
				}
				doc := f.document()
				if at < 3 && !doc.Ledger.raised() {
					t.Fatalf("unacknowledged handoff has state %q, want raised", f.outcomes())
				}
				if len(doc.Statements) != 1 {
					t.Fatalf("interrupted handoff stored %d statements", len(doc.Statements))
				}
				original := doc.Statements[0].Display.text()
				if at == 1 && !lost && (len(f.statements()) != 0 || len(f.labels()) != 0) {
					t.Fatalf("statement or label is visible before recovery: %q", f.state().Writes)
				}

				f.reopenStore()
				f.must()
				f.must()
				if !slices.Equal(f.statements(), []string{original}) || !slices.Equal(f.labels(), []string{labelActionNeeded}) || f.outcomes() != "failed failed escalated" {
					t.Fatalf("%d statements, labels %q, ledger %q", len(f.statements()), f.labels(), f.outcomes())
				}
				if st := f.ledger()[2].Statement; st.Cause != causeHarness || st.URL == "" {
					t.Errorf("recorded statement %+v", st)
				}
				labelPosts := 1
				if at == 2 && !lost {
					labelPosts++ // The first request never added the label.
				}
				f.removeLabel(labelActionNeeded)
				f.must()
				f.must()
				if f.outcomes() != "failed failed escalated released" || f.state().Issue.HasLabel(labelActionNeeded) ||
					f.writes("POST issues/7/labels") != labelPosts || f.next().kind != actPlan {
					t.Fatalf("release did not grant a fresh allowance: ledger %q, writes %q", f.outcomes(), f.state().Writes)
				}
			})
		}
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

// The ledger of issue #70 as the retired code left it.
func issue70() []Attempt {
	question := "Can the next attempt start with the gRPC and Protocol Buffers Go modules and their transitive dependencies preloaded, or can it have temporary access to a Go module proxy?"
	return []Attempt{
		{Role: config.RoleImplementer, Profile: "codex/sol/medium", Outcome: outcomeBlocked, Detail: question, Rounds: 1},
		{Role: "kindling", Outcome: outcomeStuck, Detail: "the implementer asks: " + question},
	}
}

func TestUpgradeTriagesADerivedHold(t *testing.T) {
	f := newFixture(t, labelStuck)
	f.s.cfg.Limits.Triages = 2
	f.record(issue70()...)
	if got := f.next(); got.kind != actTriage {
		t.Fatalf("next = %v (%s)", got.kind, got.reason)
	}
	f.edit(func(st *ghState) { st.Comments[7] = nil })
	f.record(append(issue70(), Attempt{Role: config.RoleTriager, Outcome: outcomeTriaged, Triage: &Triage{Action: triageRetry, Reason: "fetched now"}})...)
	f.must()
	if len(f.labels()) != 0 || len(f.statements()) != 0 || f.next().kind != actPlan {
		t.Errorf("labels %q, ledger %q", f.labels(), f.outcomes())
	}
}

func TestUpgradeHandsOverOtherHolds(t *testing.T) {
	stuck := func(detail string) Attempt { return Attempt{Role: "kindling", Outcome: outcomeStuck, Detail: detail} }
	final := stuck("the implementer asks: A?")
	final.Final = true
	for name, ledger := range map[string][]Attempt{
		"applied by hand":      {stuck("labelled kindling/stuck")},
		"never recorded":       nil,
		"harness failures":     {stuck("2 attempts in a row failed to run: signed out")},
		"triage had its say":   {final},
		"hand-applied again":   append(issue70(), impl(outcomeDone, "h1", 1)),
		"triage for the owner": append(issue70(), Attempt{Role: config.RoleTriager, Outcome: outcomeTriaged, Triage: &Triage{Action: triageMaintainer, Reason: "pay"}}),
	} {
		// Every write of the upgrade is failed in turn; 0 fails none.
		for at := 0; at <= 4; at++ {
			t.Run(name+" "+strconv.Itoa(at), func(t *testing.T) {
				f := newFixture(t, labelStuck)
				if ledger != nil {
					f.record(ledger...)
				}
				f.edit(func(st *ghState) { st.FailAt = at })
				if err := f.reconcile(); (err != nil) != (at > 0) {
					t.Fatalf("err = %v, writes %q", err, f.state().Writes)
				}
				f.must()
				f.must()
				if len(f.statements()) != 1 || !f.state().Issue.HasLabel(labelActionNeeded) || !strings.HasSuffix(f.outcomes(), "escalated") {
					t.Fatalf("%d statements, labels %q, ledger %q", len(f.statements()), f.labels(), f.outcomes())
				}
				f.removeLabel(labelActionNeeded)
				f.must()
				if len(f.labels()) != 0 || f.next().kind != actPlan {
					t.Errorf("after release: labels %q, next %v", f.labels(), f.next().kind)
				}
			})
		}
	}
}

func TestRefusedDecisionIsHandedOver(t *testing.T) {
	f := newFixture(t)
	f.record(Attempt{Role: config.RoleTriager, Outcome: outcomeTriaged, Triage: &Triage{Action: triageExisting, Issue: 7, Reason: "blocked on itself"}})
	f.must()
	if len(f.statements()) != 1 || !strings.Contains(f.statements()[0], "cannot block this one") || !slices.Equal(f.labels(), []string{labelActionNeeded}) {
		t.Errorf("labels %q, statements %q", f.labels(), f.statements())
	}
}

func TestStatementKeepsEveryPart(t *testing.T) {
	long := func(c string) string { return strings.Repeat(c, 3000) + "end" + c }
	st := Statement{Summary: long("s"), Blocks: long("b"), Why: long("w"), Do: long("d"), Cause: causeNeed, Category: "access"}
	body := renderStatement(st, Attempt{}, nil, long("e"))
	for _, c := range []string{"s", "b", "w", "d", "e"} {
		if !strings.Contains(body, long(c)) {
			t.Errorf("part %q was cut", c)
		}
	}
}

func TestLedgerShowsNoProse(t *testing.T) {
	body := renderLedger(Ledger{Attempts: []Attempt{
		{Role: config.RoleImplementer, Outcome: outcomeBlocked, Detail: "a long question"},
		{Role: "kindling", Outcome: outcomeEscalated, Statement: &Statement{URL: "https://gh.test/c/1"}},
	}})
	table, _, _ := strings.Cut(body, "<!--")
	if strings.Contains(table, "a long question") || !strings.Contains(table, "| escalated | [statement](https://gh.test/c/1) |") {
		t.Errorf("table:\n%s", table)
	}
}
