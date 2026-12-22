package filing

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
)

const (
	testRepo = "o/r"
	source   = 90
	home     = 7
	epic     = 9
	appID    = 42
)

type postedIssue struct {
	Number      int
	Title, Body string
	Labels      []string
	Fields      []github.IssueFieldValue `json:"issue_field_values"`
}

type testIssue struct {
	postedIssue
	authorID          int
	state, issueType  string
	updated, closedAt time.Time
}

type testComment struct {
	id       int64
	authorID int
	body     string
	hidden   bool
}

type fakeGitHub struct {
	t   *testing.T
	mu  sync.Mutex
	url string

	accountID       int
	issues          []testIssue
	parents         map[int]github.IssueRef
	comments        map[int][]testComment
	labels          map[int]string
	writes          []string
	lookups         []time.Time
	created         []postedIssue
	issueOutcomes   []string
	hideComment     bool
	hideIssueLookup bool
	hideParent      bool
	corpusScans     int
	nextComment     int64
	afterWrite      func(string)
	fieldValues     map[int]map[string]string
	dropPriority    bool
	hidePriority    bool
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch r.URL.Path {
	case "/repos/o/r/installation":
		g.reply(w, map[string]int{"id": 123})
	case "/app/installations/123/access_tokens":
		g.reply(w, map[string]any{"token": "test-token", "expires_at": time.Now().Add(time.Hour)})
	case "/app":
		g.reply(w, map[string]string{"slug": "seter"})
	case "/users/seter[bot]":
		g.reply(w, map[string]int{"id": g.accountID})
	case "/graphql":
		g.graph(w, r)
	case "/repos/o/r/labels":
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", "<"+g.url+r.URL.RequestURI()+"&page=2>; rel=\"next\"")
			g.reply(w, []map[string]string{{"name": "area/ui"}})
		} else {
			g.reply(w, []map[string]string{{"name": "area/Core"}})
		}
	case "/repos/o/r/issues":
		if r.Method == http.MethodPost {
			g.createIssue(w, r)
		} else {
			g.lookupIssues(w, r)
		}
	default:
		g.issueRoute(w, r)
	}
}

func (g *fakeGitHub) graph(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Query     string
		Variables struct {
			States []string
			Number int
		}
	}
	g.decode(r, &request)
	n := request.Variables.Number
	response := make(map[string]any)
	switch {
	case strings.HasPrefix(request.Query, "query TargetConfig("):
		response["issueFields"] = map[string]any{"nodes": []any{
			map[string]any{
				"__typename": "IssueFieldSingleSelect", "name": "Priority", "id": "P", "fullDatabaseId": 8000,
				"options": []map[string]string{{"name": "p0"}, {"name": "p1"}},
			},
		}}
		response["defaultBranchRef"] = map[string]any{"target": map[string]any{
			"oid": "config", "file": map[string]any{"object": map[string]string{"text": "config"}},
		}}
	case strings.HasPrefix(request.Query, "query PRs("):
		response["pullRequests"] = map[string]any{"nodes": []any{}}
	case strings.HasPrefix(request.Query, "query Issue("):
		for _, issue := range g.issues {
			if issue.Number == n {
				var values []map[string]any
				for name, value := range g.fieldValues[n] {
					values = append(values, map[string]any{
						"__typename": "IssueFieldSingleSelectValue",
						"name":       value, "field": map[string]string{"name": name},
					})
				}
				response["issue"] = map[string]any{
					"number": n, "issueFieldValues": map[string]any{"nodes": values},
					"title": issue.Title, "body": issue.Body, "state": issue.state, "author": actor(issue.authorID),
				}
				break
			}
		}
	case strings.HasPrefix(request.Query, "query Issues("):
		g.corpusScans++
		if !strings.Contains(request.Query, "closedAt") {
			g.t.Error("intake scan did not request the closing timestamp")
		}
		var nodes []map[string]any
		for _, issue := range g.issues {
			if len(request.Variables.States) != 1 || issue.state == request.Variables.States[0] {
				nodes = append(nodes, map[string]any{
					"number": issue.Number, "title": issue.Title, "body": issue.Body,
					"state": issue.state, "author": actor(issue.authorID),
					"updatedAt": issue.updated, "closedAt": issue.closedAt,
					"issueType": map[string]string{"name": issue.issueType}, "issueFieldValues": map[string]any{"nodes": []any{}},
				})
			}
		}
		response["issues"] = map[string]any{"nodes": nodes}
	case strings.HasPrefix(request.Query, "query IssueParent("):
		var parent any
		if ref := g.parents[n]; ref.Number != 0 {
			parent = map[string]any{"number": ref.Number, "repository": map[string]string{"nameWithOwner": ref.Repository}}
		}
		response["issue"] = map[string]any{"parent": parent}
	case strings.HasPrefix(request.Query, "query BranchPRs("):
		response["pullRequests"] = map[string]any{"nodes": nil}
	case strings.HasPrefix(request.Query, "query IssueComments("):
		var nodes []map[string]any
		for _, c := range g.comments[n] {
			if !c.hidden {
				nodes = append(nodes, map[string]any{
					"fullDatabaseId": strconv.FormatInt(c.id, 10),
					"author":         actor(c.authorID), "body": c.body,
				})
			}
		}
		response["issue"] = map[string]any{"comments": map[string]any{"nodes": nodes}}
	default:
		g.t.Errorf("unexpected GraphQL request %s", request.Query)
	}
	g.reply(w, map[string]any{"data": map[string]any{"repository": response}})
}

func actor(id int) map[string]any {
	kind := "User"
	if id == appID {
		kind = "Bot"
	}
	return map[string]any{"__typename": kind, "databaseId": id}
}

func (g *fakeGitHub) createIssue(w http.ResponseWriter, r *http.Request) {
	var issue postedIssue
	g.decode(r, &issue)
	issue.Number = 100 + len(g.created)
	g.created = append(g.created, issue)
	var outcome string
	if len(g.issueOutcomes) != 0 {
		outcome, g.issueOutcomes = g.issueOutcomes[0], g.issueOutcomes[1:]
	}
	if outcome != "missing" {
		g.fieldValues[issue.Number] = map[string]string{"Other": "small"}
		for _, value := range issue.Fields {
			if value.FieldID != 8000 {
				g.t.Errorf("unexpected create field %+v", value)
			}
			if !g.dropPriority {
				g.fieldValues[issue.Number]["Priority"] = value.Value
			}
		}
	}
	g.wrote("issue")
	switch outcome {
	case "missing":
		w.WriteHeader(http.StatusInternalServerError)
	case "closed":
		g.issues = append(g.issues, testIssue{postedIssue: issue, authorID: appID, state: "CLOSED"})
		w.WriteHeader(http.StatusInternalServerError)
	default:
		g.issues = append(g.issues, testIssue{postedIssue: issue, authorID: appID, state: "OPEN"})
		g.reply(w, map[string]int{"number": issue.Number})
	}
}

func (g *fakeGitHub) lookupIssues(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	since, err := time.Parse(time.RFC3339, query.Get("since"))
	if err != nil || query.Get("state") != "all" || query.Get("creator") != "seter[bot]" {
		g.t.Errorf("invalid lookup query %s", r.URL.RawQuery)
	}
	g.lookups = append(g.lookups, since)
	var rows []map[string]any
	// Include another account's results even when the creator filter was
	// supplied. The client must enforce the author check itself.
	ordered := slices.Clone(g.issues)
	slices.SortFunc(ordered, func(a, b testIssue) int { return cmp.Compare(b.Number, a.Number) })
	for _, issue := range ordered {
		if g.hideIssueLookup && issue.authorID == appID {
			continue
		}
		rows = append(rows, map[string]any{
			"number": issue.Number, "body": issue.Body, "state": issue.state,
			"user": map[string]int{"id": issue.authorID},
		})
	}
	g.reply(w, rows)
}

func (g *fakeGitHub) issueRoute(w http.ResponseWriter, r *http.Request) {
	repoPath, issuePath, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/repos/"), "/issues/")
	if !ok {
		g.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	number, suffix, _ := strings.Cut(issuePath, "/")
	n, _ := strconv.Atoi(number)
	switch r.Method + " " + suffix {
	case "POST issue-field-values":
		var request struct {
			Fields []github.IssueFieldValue `json:"issue_field_values"`
		}
		g.decode(r, &request)
		if len(request.Fields) != 1 || request.Fields[0].FieldID != 8000 || request.Fields[0].Value == "" {
			g.t.Errorf("unsafe field write %+v", request)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if !g.hidePriority {
			g.fieldValues[n]["Priority"] = request.Fields[0].Value
		}
		g.wrote(fmt.Sprintf("priority-%d", n))
		g.reply(w, nil)
	case "GET ":
		g.reply(w, map[string]int{"id": 1000 + n})
	case "POST sub_issues":
		var request struct {
			ID      int  `json:"sub_issue_id"`
			Replace bool `json:"replace_parent"`
		}
		g.decode(r, &request)
		child := request.ID - 1000
		if child < 100 || request.Replace || g.parents[child].Number != 0 {
			g.t.Errorf("unsafe parent write %+v for child %d", request, child)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if !g.hideParent {
			g.parents[child] = github.IssueRef{Number: n, Repository: repoPath}
		}
		g.wrote(fmt.Sprintf("parent-%d", child))
		g.reply(w, nil)
	case "POST comments":
		var request struct{ Body string }
		g.decode(r, &request)
		g.nextComment++
		g.comments[n] = append(g.comments[n], testComment{id: g.nextComment, authorID: appID, body: request.Body, hidden: g.hideComment})
		g.wrote(fmt.Sprintf("comment-%d", n))
		if g.hideComment {
			g.hideComment = false
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		g.reply(w, map[string]int64{"id": g.nextComment})
	case "DELETE " + suffix:
		if number != "comments" {
			g.t.Errorf("unexpected delete %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		id, _ := strconv.ParseInt(suffix, 10, 64)
		for number, comments := range g.comments {
			for i, c := range comments {
				if c.id == id && c.authorID == appID {
					g.comments[number] = append(comments[:i], comments[i+1:]...)
					g.wrote("delete-comment")
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
		}
		w.WriteHeader(http.StatusNotFound)
	case "GET labels", "POST labels":
		if r.Method == http.MethodPost {
			var request struct{ Labels []string }
			g.decode(r, &request)
			if len(request.Labels) != 1 {
				g.t.Errorf("label request %+v", request)
				return
			}
			g.labels[n] = request.Labels[0]
			g.wrote(fmt.Sprintf("label-%d", n))
		}
		var labels []map[string]string
		if label := g.labels[n]; label != "" {
			labels = append(labels, map[string]string{"name": label})
		}
		g.reply(w, labels)
	default:
		g.t.Errorf("unexpected issue request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *fakeGitHub) wrote(write string) {
	g.writes = append(g.writes, write)
	if g.afterWrite != nil {
		g.afterWrite(write)
	}
}

func (g *fakeGitHub) decode(r *http.Request, value any) {
	g.t.Helper()
	if err := json.NewDecoder(r.Body).Decode(value); err != nil {
		g.t.Error(err)
	}
}

func (g *fakeGitHub) reply(w http.ResponseWriter, value any) {
	g.t.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		g.t.Error(err)
	}
}

type testAdmitter struct{}

func (testAdmitter) IssueAdmitted(_ context.Context, issue github.Issue, _ string) (bool, error) {
	return issue.Author.ID == 1 || issue.Author.ID == appID, nil
}

type fixture struct {
	t          *testing.T
	api        *fakeGitHub
	client     *github.Client
	cache      *github.Cache
	store      *controlplane.Store
	filer      *Filer
	path       string
	now        time.Time
	userFacing bool
}

func setup(t *testing.T, cap int) *fixture {
	t.Helper()
	api := &fakeGitHub{
		t: t, parents: map[int]github.IssueRef{home: {Number: epic, Repository: testRepo}},
		comments: make(map[int][]testComment), labels: make(map[int]string), accountID: appID,
		fieldValues: make(map[int]map[string]string),
	}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	api.url = server.URL
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	client, err := github.NewClient(server.URL, testRepo, "123", pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{
		t: t, api: api, client: client, path: filepath.Join(t.TempDir(), "state.db"),
		now: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC),
	}
	f.cache = github.NewCache(client, nil, nil)
	if _, err := controlplane.Init(t.Context(), f.path, testRepo, false); err != nil {
		t.Fatal(err)
	}
	f.reopen(cap)
	t.Cleanup(func() { _ = f.store.Close() })
	return f
}

const filingTarget = `
[commands]
check = ["test"]
timeout = "1m"
[priority]
field = "Priority"
options = ["p0", "p1"]
pull_request_labels = ["prio-0", "prio-1"]
[labels]
task = ["task"]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
[intake]
required_section = "Done when"
`

func (f *fixture) reopen(cap int) {
	f.t.Helper()
	if f.store != nil {
		if err := f.store.Close(); err != nil {
			f.t.Fatal(err)
		}
	}
	store, err := controlplane.Open(f.t.Context(), f.path, testRepo)
	if err != nil {
		f.t.Fatal(err)
	}
	f.store = store

	targetConfig := filingTarget
	if f.userFacing {
		targetConfig = strings.Replace(filingTarget, "[labels]", "[labels]\nuser_facing = [\"operator-change\", \"legacy-ux\"]", 1)
	}
	if err := store.RecordTarget([]byte(targetConfig), "config"); err != nil {
		f.t.Fatal(err)
	}
	now := func() time.Time { return f.now }
	gates, err := decisions.New(store, decisions.NewAppGitHub(f.client, func(n int) string { return fmt.Sprintf("issue-%d", n) }),
		nil, decisions.Config{Prefix: "kindling", Now: now})
	if err != nil {
		f.t.Fatal(err)
	}
	f.filer, err = New(store, f.client, f.cache, testAdmitter{}, gates, Config{MaxBatch: cap, Now: now})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) loadFields() {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 5*time.Second)
	defer cancel()
	f.cache = github.NewCache(f.client, nil, func([]byte, string) error {
		cancel()
		return nil
	})
	f.cache.Run(ctx, slog.New(slog.NewTextHandler(f.t.Output(), nil)))
	if _, read := f.cache.IssueFields(); !read {
		f.t.Fatal("repository fields were not read")
	}
	f.reopen(f.filer.cfg.MaxBatch)
}

func (f *fixture) file(batch Batch) (Result, time.Duration) {
	f.t.Helper()
	result, after, err := f.filer.File(f.t.Context(), batch)
	if err != nil {
		f.t.Fatal(err)
	}
	return result, after
}

func (f *fixture) until(batch Batch, done func(Result) bool) (Result, time.Duration) {
	f.t.Helper()
	for range 30 {
		result, after := f.file(batch)
		if done(result) {
			return result, after
		}
		if after <= 0 {
			f.t.Fatalf("unexpected terminal filing result %+v", result)
		}
		f.now = f.now.Add(after)
	}
	f.t.Fatal("filing did not settle")
	return Result{}, 0
}

func (f *fixture) seed(n int, draft Draft, author int, closedAt time.Time) {
	f.t.Helper()
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	i := testIssue{
		postedIssue: postedIssue{Number: n, Title: draft.Title.Markdown(), Body: draft.Body.Markdown()},
		authorID:    author, state: "OPEN", updated: f.now.Add(-time.Hour), closedAt: closedAt,
	}
	if !closedAt.IsZero() {
		i.state = "CLOSED"
	}
	f.api.issues = append(f.api.issues, i)
}

func (f *fixture) label(n int) string {
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	return f.api.labels[n]
}

func (f *fixture) removeHold() {
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	delete(f.api.labels, home)
}

func (f *fixture) failSaveAfter(write, table string) func() {
	f.t.Helper()
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = db.Close() })
	f.api.mu.Lock()
	f.api.afterWrite = func(observed string) {
		if observed == write {
			query := fmt.Sprintf("CREATE TRIGGER lost_save BEFORE UPDATE ON %s BEGIN SELECT RAISE(ABORT, 'lost save'); END", table)
			if _, err := db.Exec(query); err != nil {
				f.t.Error(err)
			}
			f.api.afterWrite = nil
		}
	}
	f.api.mu.Unlock()
	return func() {
		f.t.Helper()
		if _, err := db.Exec("DROP TRIGGER lost_save"); err != nil {
			f.t.Fatal(err)
		}
		f.reopen(f.filer.cfg.MaxBatch)
	}
}

func makeDraft(t *testing.T, key, title, body string) Draft {
	t.Helper()
	line, err := field.NewLine(title, field.LineCap)
	if err != nil {
		t.Fatal(err)
	}
	prose, err := field.NewProse("**Done when:** "+body, field.ProseCap)
	if err != nil {
		t.Fatal(err)
	}
	return Draft{Key: key, Title: line, Body: prose, Kind: "task"}
}

func batch(drafts ...Draft) Batch {
	return Batch{Source: source, Home: home, Drafts: drafts}
}

func filed(result Result) bool {
	return result.State == Filed
}
