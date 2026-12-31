// Package githubtest supplies the HTTP fixture shared by controller tests.
package githubtest

import (
	"cmp"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

const AppID = 42

type PostedIssue struct {
	Number      int
	Title, Body string
	Labels      []string
	Milestone   int
	Fields      []github.IssueFieldValue `json:"issue_field_values"`
}

type TestIssue struct {
	PostedIssue
	AuthorID                      int
	State, StateReason, IssueType string
	Created, Updated, ClosedAt    time.Time
}

type TestMilestone struct {
	Number int
	Title  string
	Due    time.Time `json:"due_on"`
	Closed bool      `json:"-"`
}

type TestComment struct {
	ID       int64
	AuthorID int
	Body     string
	Hidden   bool
}

type Server struct {
	T   *testing.T
	Mu  sync.Mutex
	URL string

	AccountID           int
	Issues              []TestIssue
	PullRequests        []github.PR
	Parents             map[int]github.IssueRef
	Comments            map[int][]TestComment
	Labels              map[int]string
	LabelActors         map[int]int
	Milestones          []TestMilestone
	LoseMilestonePatch  bool
	DefaultBranch       string
	BranchHeads         map[string]string
	CommitParents       map[string][]string
	CommitReads         []string
	Comparisons         map[string]TestComparison
	Patches             map[string][]github.ComparedFile // GitHub compare range to files.
	CheckRuns           map[string][]TestCheckRun
	Releases            []TestRelease
	Refs                []string // Full names, including refs/.
	ListStatus          map[string]int
	PatchStatus         map[string]int
	Writes              []string
	Lookups             []time.Time
	Created             []PostedIssue
	IssueOutcomes       []string
	IssueEvents         map[int][]github.IssueEvent
	IssueReads          []int
	TimelineReads       []int
	LosePatchResponse   int
	Dispatches          []PostedDispatch
	DispatchOutcomes    []string
	WorkflowRuns        []github.WorkflowRun
	WorkflowJobs        map[int64][]github.WorkflowJob
	WorkflowArtifacts   map[int64][]github.WorkflowArtifact
	ArtifactArchives    map[int64][]byte
	ArtifactReads       []int64
	JobLogs             map[int64]string
	LogReads            []int64
	RunLookups          []string
	RunReads            []int64
	JobReads            []int64
	FailNextJobs        bool
	HideComment         bool
	FailNextComment     bool
	LoseCommentResponse bool
	HideIssueLookup     bool
	HideParent          bool
	HiddenSubIssues     []int
	DropEpicType        bool
	CorpusScans         int
	NextComment         int64
	AfterWrite          func(string)
	FieldValues         map[int]map[string]string
	DropPriority        bool
	HidePriority        bool
	Blockers            map[int][]github.IssueRef
	ExternalDependants  map[int][]github.IssueRef
	HideNextLink        bool
	hiddenWaiting       int
	RefuseLink          bool
	BlockerOnRefusal    int
	RaceLink            bool
	LinkAttempts        int
	RaceParent          bool
	ParentRefusal       string
	ParentAttempts      int
	PageSize            int
}

func New(t *testing.T) (*Server, *github.Client) {
	t.Helper()
	api := &Server{
		T:                 t,
		AccountID:         AppID,
		Parents:           make(map[int]github.IssueRef),
		Comments:          make(map[int][]TestComment),
		Labels:            make(map[int]string),
		LabelActors:       make(map[int]int),
		FieldValues:       make(map[int]map[string]string),
		Blockers:          make(map[int][]github.IssueRef),
		ListStatus:        make(map[string]int),
		PatchStatus:       make(map[string]int),
		IssueEvents:       make(map[int][]github.IssueEvent),
		WorkflowJobs:      make(map[int64][]github.WorkflowJob),
		WorkflowArtifacts: make(map[int64][]github.WorkflowArtifact),
		JobLogs:           make(map[int64]string),
		ArtifactArchives:  make(map[int64][]byte),
		DefaultBranch:     "main",
		BranchHeads:       make(map[string]string),
		CommitParents:     make(map[string][]string),
		Comparisons:       make(map[string]TestComparison),
		Patches:           make(map[string][]github.ComparedFile),
		CheckRuns:         make(map[string][]TestCheckRun),
	}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	api.URL = server.URL
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	client, err := github.NewClient(server.URL, "o/r", "123", pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
	if err != nil {
		t.Fatal(err)
	}
	return api, client
}

func (g *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.Mu.Lock()
	defer g.Mu.Unlock()
	if status := g.ListStatus[r.URL.Path]; r.Method == http.MethodGet && status != 0 {
		w.WriteHeader(status)
		return
	}
	if status := g.PatchStatus[r.URL.Path]; r.Method == http.MethodPatch && status != 0 {
		w.WriteHeader(status)
		return
	}
	switch r.URL.Path {
	case "/repos/o/r/installation":
		g.reply(w, map[string]int{"id": 123})
	case "/app/installations/123/access_tokens":
		g.reply(w, map[string]any{"token": "test-token", "expires_at": time.Now().Add(time.Hour)})
	case "/app":
		g.reply(w, map[string]string{"slug": "seter"})
	case "/users/seter[bot]":
		g.reply(w, map[string]int{"id": g.AccountID})
	case "/graphql":
		g.graph(w, r)
	case "/repos/o/r/labels":
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", "<"+g.URL+r.URL.RequestURI()+"&page=2>; rel=\"next\"")
			g.reply(w, []map[string]string{{"name": "area/ui"}})
		} else {
			g.reply(w, []map[string]string{{"name": "area/Core"}})
		}
	case "/repos/o/r/milestones":
		g.milestones(w, r)
	case "/repos/o/r":
		g.reply(w, map[string]string{"default_branch": g.DefaultBranch})
	case "/repos/o/r/commits":
		g.commits(w, r)
	case "/repos/o/r/releases":
		g.reply(w, g.Releases)
	case "/repos/o/r/issues":
		if r.Method == http.MethodPost {
			g.createIssue(w, r)
		} else {
			g.lookupIssues(w, r)
		}
	default:
		if prefix, ok := strings.CutPrefix(r.URL.Path, "/repos/o/r/git/matching-refs/"); ok && r.Method == http.MethodGet {
			g.matchingRefs(w, prefix)
		} else if object, ok := strings.CutPrefix(r.URL.Path, "/fixture-download/"); ok {
			g.download(w, r, object)
		} else if action, ok := strings.CutPrefix(r.URL.Path, "/repos/o/r/actions/"); ok {
			g.actions(w, r, action)
		} else if branch, ok := strings.CutPrefix(r.URL.Path, "/repos/o/r/git/ref/heads/"); ok {
			g.branchHead(w, branch)
		} else if key, ok := strings.CutPrefix(r.URL.Path, "/repos/o/r/compare/"); ok {
			g.compare(w, key)
		} else if commit, ok := strings.CutPrefix(r.URL.Path, "/repos/o/r/commits/"); ok && strings.HasSuffix(commit, "/check-runs") {
			g.checkRuns(w, r, strings.TrimSuffix(commit, "/check-runs"))
		} else if number, ok := strings.CutPrefix(r.URL.Path, "/repos/o/r/milestones/"); ok && r.Method == http.MethodPatch {
			g.patchMilestone(w, r, number)
		} else {
			g.issueRoute(w, r)
		}
	}
}

func (g *Server) matchingRefs(w http.ResponseWriter, prefix string) {
	type row struct {
		Ref string `json:"ref"`
	}
	matches := make([]row, 0)
	for _, ref := range g.Refs {
		if strings.HasPrefix(ref, "refs/"+prefix) {
			matches = append(matches, row{Ref: ref})
		}
	}
	for branch := range g.BranchHeads {
		ref := "refs/heads/" + branch
		if strings.HasPrefix(ref, "refs/"+prefix) && !slices.Contains(g.Refs, ref) {
			matches = append(matches, row{Ref: ref})
		}
	}
	slices.SortFunc(matches, func(a, b row) int { return cmp.Compare(a.Ref, b.Ref) })
	g.reply(w, matches)
}

func (g *Server) graph(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Query     string
		Variables struct {
			States []string
			Number int
			After  string
			Branch string
		}
	}
	g.decode(r, &request)
	n := request.Variables.Number
	response := make(map[string]any)
	switch {
	case strings.HasPrefix(request.Query, "query TargetConfig("):
		response["issueFields"] = map[string]any{"nodes": []any{
			map[string]any{
				"__typename":     "IssueFieldSingleSelect",
				"name":           "Priority",
				"id":             "P",
				"fullDatabaseId": 8000,
				"options":        []map[string]string{{"name": "p0"}, {"name": "p1"}},
			},
		}}
		response["defaultBranchRef"] = map[string]any{"target": map[string]any{
			"oid":  "config",
			"file": map[string]any{"object": map[string]string{"text": "config"}},
		}}
	case strings.HasPrefix(request.Query, "query PRs("), strings.HasPrefix(request.Query, "query BranchPRs("):
		var nodes []map[string]any
		for _, pr := range g.PullRequests {
			if request.Variables.Branch != "" && pr.HeadRef != request.Variables.Branch {
				continue
			}
			if len(request.Variables.States) != 0 && !slices.Contains(request.Variables.States, pr.State) {
				continue
			}
			nodes = append(nodes, map[string]any{
				"number":            pr.Number,
				"state":             pr.State,
				"merged":            pr.Merged,
				"mergedAt":          pr.MergedAt,
				"headRefOid":        pr.HeadOID,
				"headRefName":       pr.HeadRef,
				"isCrossRepository": pr.IsCrossRepository,
				"updatedAt":         pr.UpdatedAt,
			})
		}
		response["pullRequests"] = map[string]any{"nodes": nodes}
	case strings.HasPrefix(request.Query, "query Issue("):
		g.IssueReads = append(g.IssueReads, n)
		for _, issue := range g.Issues {
			if issue.Number == n {
				node := g.issueNode(issue)
				events := g.IssueEvents[n]
				for i := len(events) - 1; i >= 0; i-- {
					if events[i].Event == "sub_issue_removed" {
						node["subIssueRemoval"] = map[string]any{"nodes": []map[string]string{{"id": strconv.FormatInt(events[i].ID, 10)}}}
						break
					}
				}
				response["issue"] = node
				break
			}
		}
	case strings.HasPrefix(request.Query, "query Blockers("):
		response["issue"] = map[string]any{"blockedBy": g.blockerPage(n, request.Variables.After)}
	case strings.HasPrefix(request.Query, "query SubIssues("):
		response["issue"] = map[string]any{"subIssues": g.subIssuePage(n, request.Variables.After)}
	case strings.HasPrefix(request.Query, "query Dependants("):
		var nodes []map[string]any
		for _, issue := range g.Issues {
			if slices.Contains(g.Blockers[issue.Number], github.IssueRef{Number: n, Repository: "o/r"}) {
				nodes = append(nodes, map[string]any{"number": issue.Number, "state": issue.State, "repository": map[string]string{"nameWithOwner": "o/r"}})
			}
		}
		for _, ref := range g.ExternalDependants[n] {
			nodes = append(nodes, map[string]any{"number": ref.Number, "state": "OPEN", "repository": map[string]string{"nameWithOwner": ref.Repository}})
		}
		response["issue"] = map[string]any{"blocking": g.page(nodes, request.Variables.After)}
	case strings.HasPrefix(request.Query, "query Issues("):
		g.CorpusScans++
		if !strings.Contains(request.Query, "closedAt") {
			g.T.Error("intake scan did not request the closing timestamp")
		}
		var nodes []map[string]any
		for _, issue := range g.Issues {
			if len(request.Variables.States) != 1 || issue.State == request.Variables.States[0] {
				nodes = append(nodes, g.issueNode(issue))
			}
		}
		response["issues"] = map[string]any{"nodes": nodes}
	case strings.HasPrefix(request.Query, "query IssueParent("):
		response["issue"] = map[string]any{"parent": refNode(g.Parents[n])}
	case strings.HasPrefix(request.Query, "query IssueComments("):
		var nodes []map[string]any
		for _, c := range g.Comments[n] {
			if !c.Hidden {
				nodes = append(nodes, map[string]any{
					"fullDatabaseId": strconv.FormatInt(c.ID, 10),
					"author":         actor(c.AuthorID),
					"body":           c.Body,
				})
			}
		}
		response["issue"] = map[string]any{"comments": map[string]any{"nodes": nodes}}
	default:
		g.T.Errorf("unexpected GraphQL request %s", request.Query)
	}
	g.reply(w, map[string]any{"data": map[string]any{"repository": response}})
}

func (g *Server) issueNode(issue TestIssue) map[string]any {
	n := issue.Number
	var values []map[string]any
	for name, value := range g.FieldValues[n] {
		values = append(values, map[string]any{
			"__typename": "IssueFieldSingleSelectValue",
			"name":       value,
			"field":      map[string]string{"name": name},
		})
	}
	var milestone any
	if m := g.issueMilestone(issue); m != nil {
		milestone = map[string]any{"number": m.Number, "title": m.Title}
	}
	return map[string]any{
		"number":           n,
		"issueFieldValues": map[string]any{"nodes": values},
		"blockedBy":        g.blockerPage(n, ""),
		"labels":           map[string]any{"nodes": labelNodes(issue.Labels, g.Labels[n])},
		"parent":           refNode(g.Parents[n]),
		"subIssues":        g.subIssuePage(n, ""),
		"title":            issue.Title,
		"body":             issue.Body,
		"state":            issue.State,
		"author":           actor(issue.AuthorID),
		"stateReason":      strings.ToUpper(issue.StateReason),
		"milestone":        milestone,
		"timelineItems":    g.timeline(n),
		"createdAt":        issue.Created,
		"updatedAt":        issue.Updated,
		"closedAt":         issue.ClosedAt,
		"issueType":        map[string]string{"name": issue.IssueType},
	}
}

func labelNodes(labels []string, extra string) []map[string]string {
	var nodes []map[string]string
	for _, label := range labels {
		nodes = append(nodes, map[string]string{"name": label})
	}
	if extra != "" {
		nodes = append(nodes, map[string]string{"name": extra})
	}
	return nodes
}

func (g *Server) blockerPage(n int, after string) map[string]any {
	refs := g.Blockers[n]
	if g.hiddenWaiting == n {
		refs = refs[:len(refs)-1]
		g.hiddenWaiting = 0
	}
	var nodes []map[string]any
	for _, ref := range refs {
		nodes = append(nodes, refNode(ref))
	}
	return g.page(nodes, after)
}

func refNode(ref github.IssueRef) map[string]any {
	if ref.Number == 0 {
		return nil
	}
	return map[string]any{"number": ref.Number, "repository": map[string]string{"nameWithOwner": ref.Repository}}
}

func (g *Server) subIssuePage(n int, after string) map[string]any {
	var nodes []map[string]any
	for _, child := range slices.Sorted(maps.Keys(g.Parents)) {
		if !slices.Contains(g.HiddenSubIssues, child) && g.Parents[child] == (github.IssueRef{Number: n, Repository: "o/r"}) {
			nodes = append(nodes, refNode(github.IssueRef{Number: child, Repository: "o/r"}))
		}
	}
	return g.page(nodes, after)
}

func (g *Server) page(nodes []map[string]any, after string) map[string]any {
	start, _ := strconv.Atoi(after)
	end := len(nodes)
	if g.PageSize > 0 {
		end = min(end, start+g.PageSize)
	}
	return map[string]any{"nodes": nodes[start:end], "pageInfo": map[string]any{"hasNextPage": end < len(nodes), "endCursor": strconv.Itoa(end)}}
}

func actor(ID int) map[string]any {
	kind := "User"
	if ID == AppID {
		kind = "Bot"
	}
	return map[string]any{"__typename": kind, "databaseId": ID}
}

func (g *Server) issueMilestone(issue TestIssue) *TestMilestone {
	for _, m := range g.Milestones {
		if m.Number == issue.Milestone {
			return &m
		}
	}
	return nil
}

func (g *Server) timeline(n int) map[string]any {
	var nodes []map[string]any
	if label := g.Labels[n]; label != "" && g.LabelActors[n] > 0 {
		nodes = append(nodes, map[string]any{
			"label":     map[string]string{"name": label},
			"actor":     actor(g.LabelActors[n]),
			"createdAt": time.Unix(1, 0).UTC(),
		})
	}
	return map[string]any{"nodes": nodes, "totalCount": len(nodes)}
}

func (g *Server) milestones(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var milestone TestMilestone
		g.decode(r, &milestone)
		for _, existing := range g.Milestones {
			if existing.Title == milestone.Title {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			milestone.Number = max(milestone.Number, existing.Number)
		}
		milestone.Number++
		g.Milestones = append(g.Milestones, milestone)
		g.wrote("milestone")
		g.reply(w, milestone)
		return
	}
	state := r.URL.Query().Get("state")
	if r.Method != http.MethodGet || (state != "open" && state != "all") {
		g.T.Errorf("invalid milestone list request %s %s", r.Method, r.URL)
	}
	type listedMilestone struct {
		TestMilestone
		State string `json:"state"`
	}
	listed := make([]listedMilestone, 0, len(g.Milestones))
	for _, milestone := range g.Milestones {
		if state == "all" || !milestone.Closed {
			entry := listedMilestone{TestMilestone: milestone, State: "open"}
			if milestone.Closed {
				entry.State = "closed"
			}
			listed = append(listed, entry)
		}
	}
	if g.PageSize > 0 {
		start, _ := strconv.Atoi(r.URL.Query().Get("after"))
		end := min(len(listed), start+g.PageSize)
		if end < len(listed) {
			query := r.URL.Query()
			query.Set("after", strconv.Itoa(end))
			w.Header().Set("Link", "<"+g.URL+r.URL.Path+"?"+query.Encode()+">; rel=\"next\"")
		}
		listed = listed[start:end]
	}
	g.reply(w, listed)
}

func (g *Server) createIssue(w http.ResponseWriter, r *http.Request) {
	var issue PostedIssue
	g.decode(r, &issue)
	issue.Number = 100 + len(g.Created)
	g.Created = append(g.Created, issue)
	var outcome string
	if len(g.IssueOutcomes) != 0 {
		outcome, g.IssueOutcomes = g.IssueOutcomes[0], g.IssueOutcomes[1:]
	}
	if outcome != "missing" && outcome != "timeout" && outcome != "refused" {
		g.FieldValues[issue.Number] = map[string]string{"Other": "small"}
		for _, value := range issue.Fields {
			if value.FieldID != 8000 {
				g.T.Errorf("unexpected create field %+v", value)
			}
			if !g.DropPriority {
				g.FieldValues[issue.Number]["Priority"] = value.Value
			}
		}
	}
	g.wrote("issue")
	switch outcome {
	case "missing":
		w.WriteHeader(http.StatusInternalServerError)
	case "timeout":
		w.WriteHeader(http.StatusGatewayTimeout)
	case "refused":
		w.WriteHeader(http.StatusForbidden)
	case "closed":
		g.Issues = append(g.Issues, TestIssue{PostedIssue: issue, AuthorID: AppID, State: "CLOSED"})
		w.WriteHeader(http.StatusInternalServerError)
	default:
		opened := TestIssue{PostedIssue: issue, AuthorID: AppID, State: "OPEN"}
		g.Issues = append(g.Issues, opened)
		g.appendMilestoneEvent(opened, "milestoned")
		if outcome == "lost" {
			w.WriteHeader(http.StatusInternalServerError)
		} else {
			g.reply(w, map[string]int{"number": issue.Number})
		}
	}
}

func (g *Server) lookupIssues(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	milestone, _ := strconv.Atoi(query.Get("milestone"))
	openMilestone := query.Get("state") == "open" && milestone != 0 && query.Get("creator") == ""
	if !openMilestone && (query.Get("state") != "all" || query.Get("creator") != "seter[bot]") {
		g.T.Errorf("invalid lookup query %s", r.URL.RawQuery)
	}
	if milestone == 0 {
		since, err := time.Parse(time.RFC3339, query.Get("since"))
		if err != nil {
			g.T.Errorf("invalid lookup time %s", r.URL.RawQuery)
		}
		g.Lookups = append(g.Lookups, since)
	}
	var rows []map[string]any
	// Include another account's results even when the creator filter was
	// supplied. The client must enforce the author check itself.
	ordered := slices.Clone(g.Issues)
	slices.SortFunc(ordered, func(a, b TestIssue) int { return cmp.Compare(b.Number, a.Number) })
	for _, issue := range ordered {
		if milestone != 0 && issue.Milestone != milestone {
			continue
		}
		if openMilestone && issue.State != "OPEN" || !openMilestone && g.HideIssueLookup && issue.AuthorID == AppID {
			continue
		}
		rows = append(rows, map[string]any{
			"number":       issue.Number,
			"body":         issue.Body,
			"state":        issue.State,
			"state_reason": issue.StateReason,
			"user":         map[string]int{"id": issue.AuthorID},
		})
	}
	g.reply(w, rows)
}

func (g *Server) issueRoute(w http.ResponseWriter, r *http.Request) {
	repoPath, issuePath, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/repos/"), "/issues/")
	if !ok {
		g.T.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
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
			g.T.Errorf("unsafe field write %+v", request)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if !g.HidePriority {
			g.FieldValues[n]["Priority"] = request.Fields[0].Value
		}
		g.wrote(fmt.Sprintf("priority-%d", n))
		g.reply(w, nil)
	case "POST dependencies/blocked_by":
		g.LinkAttempts++
		var request struct {
			ID int `json:"issue_id"`
		}
		g.decode(r, &request)
		if g.RefuseLink {
			if g.BlockerOnRefusal != 0 && len(g.Blockers[n]) < issues.RelationLimit {
				g.Blockers[n] = append(g.Blockers[n], github.IssueRef{Number: g.BlockerOnRefusal, Repository: repoPath})
			}
			w.WriteHeader(http.StatusUnprocessableEntity)
			g.reply(w, map[string]string{"message": "This dependency cannot be added"})
			return
		}
		blocker := request.ID - 1000
		ref := github.IssueRef{Number: blocker, Repository: repoPath}
		if !slices.Contains(g.Blockers[n], ref) {
			if len(g.Blockers[n]) >= issues.RelationLimit {
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			g.Blockers[n] = append(g.Blockers[n], ref)
		}
		if g.RaceLink {
			g.RaceLink = false
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if g.HideNextLink {
			g.HideNextLink = false
			g.hiddenWaiting = n
		}
		g.wrote(fmt.Sprintf("link-%d-%d", n, blocker))
		g.reply(w, nil)
	case "PATCH ":
		g.patchIssue(w, r, n)
	case "GET ":
		g.reply(w, map[string]int{"id": 1000 + n})
	case "POST sub_issues":
		g.ParentAttempts++
		var request struct {
			ID      int  `json:"sub_issue_id"`
			Replace bool `json:"replace_parent"`
		}
		g.decode(r, &request)
		child := request.ID - 1000
		if child < 100 || request.Replace || g.Parents[child].Number != 0 {
			g.T.Errorf("unsafe parent write %+v for child %d", request, child)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if g.ParentRefusal != "" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			g.reply(w, map[string]string{"message": g.ParentRefusal})
			return
		}
		count := 0
		for _, parent := range g.Parents {
			if parent == (github.IssueRef{Number: n, Repository: repoPath}) {
				count++
			}
		}
		if count >= issues.RelationLimit {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if !g.HideParent {
			g.Parents[child] = github.IssueRef{Number: n, Repository: repoPath}
		}
		if g.RaceParent {
			g.RaceParent = false
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		g.wrote(fmt.Sprintf("parent-%d", child))
		g.reply(w, nil)
	case "POST comments":
		var request struct{ Body string }
		g.decode(r, &request)
		if g.FailNextComment {
			g.FailNextComment = false
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		g.NextComment++
		g.Comments[n] = append(g.Comments[n], TestComment{ID: g.NextComment, AuthorID: AppID, Body: request.Body, Hidden: g.HideComment})
		g.wrote(fmt.Sprintf("comment-%d", n))
		if g.HideComment {
			g.HideComment = false
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if g.LoseCommentResponse {
			g.LoseCommentResponse = false
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		g.reply(w, map[string]int64{"id": g.NextComment})
	case "DELETE " + suffix:
		if number != "comments" {
			g.T.Errorf("unexpected delete %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ID, _ := strconv.ParseInt(suffix, 10, 64)
		for number, Comments := range g.Comments {
			for i, c := range Comments {
				if c.ID == ID && c.AuthorID == AppID {
					g.Comments[number] = append(Comments[:i], Comments[i+1:]...)
					g.wrote("delete-comment")
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
		}
		w.WriteHeader(http.StatusNotFound)
	case "GET timeline":
		g.TimelineReads = append(g.TimelineReads, n)
		g.reply(w, g.IssueEvents[n])
	case "GET labels", "POST labels":
		if r.Method == http.MethodPost {
			var request struct{ Labels []string }
			g.decode(r, &request)
			if len(request.Labels) != 1 {
				g.T.Errorf("label request %+v", request)
				return
			}
			g.Labels[n] = request.Labels[0]
			g.LabelActors[n] = AppID
			g.wrote(fmt.Sprintf("label-%d", n))
		}
		var Labels []map[string]string
		if label := g.Labels[n]; label != "" {
			Labels = append(Labels, map[string]string{"name": label})
		}
		g.reply(w, Labels)
	default:
		g.T.Errorf("unexpected issue request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *Server) patchIssue(w http.ResponseWriter, r *http.Request, n int) {
	var request struct {
		State       string
		StateReason string `json:"state_reason"`
		DuplicateID int    `json:"duplicate_issue_id"`
		Milestone   json.RawMessage
		Title       *string
		Body        *string
		Type        string
	}
	g.decode(r, &request)
	i := slices.IndexFunc(g.Issues, func(issue TestIssue) bool { return issue.Number == n })
	if i < 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	issue := &g.Issues[i]
	switch {
	case request.Milestone != nil:
		var milestone int
		if err := json.Unmarshal(request.Milestone, &milestone); err != nil {
			g.T.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if issue.Milestone != milestone {
			g.appendMilestoneEvent(*issue, "demilestoned")
			issue.Milestone = milestone
			g.appendMilestoneEvent(*issue, "milestoned")
		}
		g.wrote(fmt.Sprintf("milestone-%d-to-%d", n, milestone))
	case request.Title != nil || request.Body != nil:
		if request.Body != nil {
			issue.Body = *request.Body
		}
		if request.Title != nil {
			issue.Title = *request.Title
			g.wrote(fmt.Sprintf("retitle-%d", n))
		} else {
			g.wrote(fmt.Sprintf("body-%d", n))
		}
	case request.Type != "":
		if !g.DropEpicType {
			issue.IssueType = request.Type
		}
		g.wrote(fmt.Sprintf("type-%d", n))
		g.reply(w, map[string]any{"type": map[string]string{"name": request.Type}})
		return
	case request.State == "closed":
		issue.State = "CLOSED"
		issue.StateReason = request.StateReason
		if request.StateReason == "duplicate" {
			g.wrote(fmt.Sprintf("duplicate-%d-of-%d", n, request.DuplicateID-1000))
		} else {
			g.wrote(fmt.Sprintf("close-%d", n))
		}
	default:
		g.T.Errorf("unexpected issue patch %+v", request)
	}
	if g.LosePatchResponse == n {
		g.LosePatchResponse = 0
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	g.reply(w, nil)
}

func (g *Server) appendMilestoneEvent(issue TestIssue, kind string) {
	if m := g.issueMilestone(issue); m != nil {
		event := github.IssueEvent{Event: kind}
		event.Actor.ID = int64(g.AccountID)
		event.Milestone.Title = m.Title
		g.IssueEvents[issue.Number] = append(g.IssueEvents[issue.Number], event)
	}
}

func (g *Server) wrote(write string) {
	g.Writes = append(g.Writes, write)
	if g.AfterWrite != nil {
		g.AfterWrite(write)
	}
}

func (g *Server) decode(r *http.Request, value any) {
	g.T.Helper()
	if err := json.NewDecoder(r.Body).Decode(value); err != nil {
		g.T.Error(err)
	}
}

func (g *Server) reply(w http.ResponseWriter, value any) {
	g.T.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		g.T.Error(err)
	}
}
