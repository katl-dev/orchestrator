package merge

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/controlplane/logread"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/queue"
	"github.com/katl-dev/orchestrator/review"
)

const (
	ciLogMarker = "CI marker 501"
	vmLogMarker = "VM marker 502"
)

type mergeAPI struct {
	t                           *testing.T
	mu                          sync.Mutex
	url, head                   string
	method                      string
	title, body                 string
	queued                      bool
	merged                      bool
	closed                      bool
	removal                     queue.RemovalEvent
	enqueues                    int
	jobLogReads                 map[string]int
	labels                      map[int]string
	comments                    map[int][]map[string]any
	nextComment                 int
	causeTitle, causeBody       string
	causeCreates, blockerWrites int
	causeClosed                 bool
	loseCauseResponse           bool
	causeLookups                int

	loseCommentOn int
	hiddenComment int
}

func fakeClient(t *testing.T) (*github.Client, *mergeAPI) {
	t.Helper()
	fake := &mergeAPI{
		t:           t,
		head:        headA,
		method:      "SQUASH",
		title:       "PR_TITLE",
		body:        "PR_BODY",
		removal:     queue.RemovalEvent{ID: "earlier", Reason: "failed_checks", ActorLogin: "operator", ActorID: 50, Group: "group-commit"},
		labels:      make(map[int]string),
		comments:    make(map[int][]map[string]any),
		jobLogReads: make(map[string]int),
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	fake.url = server.URL
	client, err := github.NewClient(server.URL, "o/r", "42", pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
	if err != nil {
		t.Fatal(err)
	}
	return client, fake
}

func (g *mergeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		g.t.Error(err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if strings.Contains(string(raw), "enablePullRequestAutoMerge") {
		g.t.Error("request tried to enable auto-merge")
	}
	switch r.URL.Path {
	case "/repos/o/r/installation":
		g.reply(w, map[string]any{"id": 123})
	case "/app/installations/123/access_tokens":
		g.reply(w, map[string]any{"token": "test-token", "expires_at": time.Now().Add(time.Hour)})
	case "/app":
		g.reply(w, map[string]string{"slug": "seter"})
	case "/users/seter[bot]":
		g.reply(w, map[string]int{"id": 42})
	case "/repos/o/r/activity":
		g.reply(w, []any{})
	case "/graphql":
		g.graph(w, raw)
	case "/repos/o/r/issues":
		if r.Method == http.MethodGet && r.URL.Query().Get("state") == "all" &&
			r.URL.Query().Get("creator") == "seter[bot]" && r.URL.Query().Get("since") != "" {
			g.causeLookups++
			var found []map[string]any
			if g.causeCreates > 0 {
				found = append(found, map[string]any{"number": 81, "body": g.causeBody, "state": "open", "user": map[string]int{"id": 42}})
			}
			g.reply(w, found)
			return
		}
		var draft struct {
			Title, Body string
			Labels      []string
		}
		if r.Method != http.MethodPost || json.Unmarshal(raw, &draft) != nil ||
			!slices.Contains(draft.Labels, "bug") || g.causeCreates != 0 {
			g.t.Errorf("unexpected cause create %s %s", r.Method, raw)
		}
		g.causeCreates++
		g.causeTitle, g.causeBody = draft.Title, draft.Body
		if g.loseCauseResponse {
			g.loseCauseResponse = false
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		g.reply(w, map[string]int{"number": 81})
	case "/repos/o/r/issues/81":
		if r.Method != http.MethodGet {
			g.t.Errorf("unexpected cause request %s %s", r.Method, raw)
		}
		g.reply(w, map[string]int{"id": 81000})
	case "/repos/o/r/issues/7/dependencies/blocked_by":
		if r.Method != http.MethodPost || string(raw) != `{"issue_id":81000}` || g.blockerWrites != 0 {
			g.t.Errorf("unexpected blocker write %s %s", r.Method, raw)
		}
		g.blockerWrites++
		g.reply(w, nil)
	case "/repos/o/r/issues/7":
		if r.Method != http.MethodPatch || !strings.Contains(string(raw), `"state":"closed"`) {
			g.t.Errorf("unexpected issue write %s %s", r.Method, raw)
		}
		g.closed = true
		g.reply(w, nil)
	case "/repos/o/r/issues/7/comments", "/repos/o/r/issues/24/comments", "/repos/o/r/issues/81/comments":
		number := itemNumber(r)
		var body struct{ Body string }
		if r.Method != http.MethodPost || json.Unmarshal(raw, &body) != nil {
			g.t.Errorf("unexpected comment write %s %s", r.Method, raw)
		}
		g.nextComment++
		g.comments[number] = append(g.comments[number], map[string]any{
			"fullDatabaseId": strconv.Itoa(g.nextComment),
			"body":           body.Body,
			"url":            fmt.Sprintf("https://example.com/comment/%d", g.nextComment),
			"author":         map[string]any{"__typename": "Bot", "databaseId": 42},
		})
		if number == g.loseCommentOn {
			g.loseCommentOn = 0
			g.hiddenComment = g.nextComment
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		g.reply(w, map[string]int{"id": g.nextComment})
	case "/repos/o/r/issues/7/timeline", "/repos/o/r/issues/24/timeline":
		if r.Method != http.MethodGet {
			g.t.Errorf("unexpected timeline request %s %s", r.Method, r.URL)
		}
		g.reply(w, []github.IssueEvent{})
	case "/repos/o/r/issues/7/labels", "/repos/o/r/issues/24/labels":
		number := itemNumber(r)
		if r.Method == http.MethodPost {
			var request struct{ Labels []string }
			if err := json.Unmarshal(raw, &request); err != nil || len(request.Labels) != 1 {
				g.t.Errorf("invalid label request %s", raw)
			} else {
				g.labels[number] = request.Labels[0]
			}
		}
		if label := g.labels[number]; label != "" {
			g.reply(w, []map[string]string{{"name": label}})
		} else {
			g.reply(w, []string{})
		}
	case "/repos/o/r/compare/main...group-commit":
		g.reply(w, map[string]any{"behind_by": 1, "merge_base_commit": map[string]string{"sha": "group-base"}})
	case "/repos/o/r/compare/group-base...group-commit":
		g.reply(w, map[string]any{"commits": []any{}})
	case "/repos/o/r/compare/group-base..." + headA:
		g.reply(w, map[string]any{"files": []any{}})
	case "/repos/o/r/commits/group-base/check-runs":
		g.reply(w, map[string]any{"check_runs": []any{}})
	case "/repos/o/r/commits/group-commit/check-runs":
		if r.URL.Query().Get("filter") != "all" {
			g.t.Error("check runs must include all conclusions")
		}
		if r.URL.Query().Get("page") == "2" {
			g.reply(w, map[string]any{"check_runs": []map[string]any{
				{"id": 502, "name": "VM", "details_url": "https://example.com/vm", "conclusion": "timed_out"},
			}})
		} else {
			w.Header().Set("Link", "<"+g.url+r.URL.RequestURI()+"&page=2>; rel=\"next\"")
			g.reply(w, map[string]any{"check_runs": []map[string]any{
				{"id": 501, "name": "CI", "html_url": "https://example.com/ci", "conclusion": "failure"},
				{"name": "Build", "conclusion": "success"},
			}})
		}
	case "/repos/o/r/actions/jobs/501/logs", "/repos/o/r/actions/jobs/502/logs":
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/o/r/actions/jobs/"), "/logs")
		g.jobLogReads[id]++
		w.Header().Set("Location", g.url+"/job-logs/"+id)
		w.WriteHeader(http.StatusFound)
	case "/job-logs/501", "/job-logs/502":
		marker := ciLogMarker
		if r.URL.Path == "/job-logs/502" {
			marker = vmLogMarker
		}
		// Keep the marker on line 2, outside the ten-line fallback tail.
		_, _ = io.WriteString(w, "setup\n"+marker+"\n"+strings.Repeat("cleanup\n", 12))
	default:
		if id, ok := strings.CutPrefix(r.URL.Path, "/repos/o/r/issues/comments/"); ok && r.Method == http.MethodDelete {
			for number, comments := range g.comments {
				g.comments[number] = slices.DeleteFunc(comments, func(comment map[string]any) bool {
					return comment["fullDatabaseId"] == id
				})
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		g.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func itemNumber(r *http.Request) int {
	number, _ := strconv.Atoi(strings.Split(r.URL.Path, "/")[5])
	return number
}

func (g *mergeAPI) graph(w http.ResponseWriter, raw []byte) {
	var in struct {
		Query     string
		Variables struct {
			ID, Head string
			Number   int
			States   []string
		}
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		g.t.Error(err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	state := "OPEN"
	if g.merged {
		state = "MERGED"
	}
	pr := map[string]any{
		"number":         prNum,
		"id":             "PR-node",
		"title":          "Title",
		"body":           "",
		"baseRefName":    "main",
		"headRefOid":     g.head,
		"headRefName":    workitem.Branch(issue),
		"merged":         g.merged,
		"state":          state,
		"isInMergeQueue": g.queued,
		"author":         map[string]any{"__typename": "Bot", "databaseId": 42},
	}
	repo := make(map[string]any)
	switch {
	case strings.HasPrefix(in.Query, "mutation Enqueue"):
		if in.Variables.ID != "PR-node" || in.Variables.Head != g.head ||
			!strings.Contains(in.Query, "expectedHeadOid: $head") || g.queued {
			g.t.Errorf("unguarded or repeated enqueue %s", raw)
		}
		g.enqueues++
		g.queued = true
		g.reply(w, map[string]any{"data": map[string]any{"enqueuePullRequest": map[string]any{"mergeQueueEntry": map[string]string{"id": "entry"}}}})
		return
	case strings.HasPrefix(in.Query, "query MergeSnapshot"):
		query := strings.Join(strings.Fields(in.Query), " ")
		for _, required := range []string{
			"mergeQueue { configuration { mergeMethod } }",
			"last: 1",
			"id reason beforeCommit { oid }",
			"actor { login ... on User { databaseId } ... on Bot { databaseId } }",
		} {
			if !strings.Contains(query, required) {
				g.t.Errorf("merge snapshot missing %q", required)
			}
		}
		timestamp := "2026-12-12T11:00:00Z"
		if g.removal.ID != "earlier" {
			// Identity is authoritative even when the new event's clock is earlier.
			timestamp = "2026-12-12T10:00:00Z"
		}
		removal := map[string]any{"id": g.removal.ID, "reason": g.removal.Reason, "createdAt": timestamp}
		if g.removal.Group != "" {
			removal["beforeCommit"] = map[string]string{"oid": g.removal.Group}
		}
		if g.removal.ActorLogin != "" || g.removal.ActorID != 0 {
			removal["actor"] = map[string]any{"login": g.removal.ActorLogin, "databaseId": g.removal.ActorID}
		}
		pr["timelineItems"] = map[string]any{"nodes": []map[string]any{removal}}
		repo["pullRequest"] = pr
		repo["defaultBranchRef"] = map[string]string{"name": "main"}
		repo["squashMergeCommitTitle"], repo["squashMergeCommitMessage"] = g.title, g.body
		repo["mergeQueue"] = map[string]any{"configuration": map[string]string{"mergeMethod": g.method}}
	case strings.HasPrefix(in.Query, "query BranchPRs"):
		pr["labels"] = g.graphLabels(prNum)
		repo["pullRequests"] = map[string]any{"nodes": []any{pr}}
	case strings.HasPrefix(in.Query, "query PR("):
		if in.Variables.Number == prNum {
			repo["pullRequest"] = pr
		}
	case strings.HasPrefix(in.Query, "query IssueComments"):
		number := in.Variables.Number
		if number == issue || number == 81 {
			repo["issue"] = map[string]any{"comments": map[string]any{"nodes": g.visibleComments(number)}}
		}
	case strings.HasPrefix(in.Query, "query IssueParent"):
		repo["issue"] = map[string]any{"parent": nil}
	case strings.HasPrefix(in.Query, "query Issues("):
		var nodes []map[string]any
		if g.causeCreates != 0 && !g.causeClosed && slices.Contains(in.Variables.States, "OPEN") {
			nodes = append(nodes, g.causeIssue())
		}
		repo["issues"] = map[string]any{"nodes": nodes}
	case strings.HasPrefix(in.Query, "query PRComments"):
		repo["pullRequest"] = map[string]any{"comments": map[string]any{"nodes": g.visibleComments(prNum)}}
	case strings.HasPrefix(in.Query, "query Issue("):
		if in.Variables.Number == 81 {
			repo["issue"] = g.causeIssue()
			break
		}
		issueState := "OPEN"
		if g.closed {
			issueState = "CLOSED"
		}
		node := map[string]any{
			"number":           issue,
			"state":            issueState,
			"labels":           g.graphLabels(issue),
			"author":           map[string]any{"__typename": "Bot", "databaseId": 42},
			"issueFieldValues": map[string]any{"nodes": []any{}},
		}
		if g.blockerWrites != 0 {
			node["blockedBy"] = map[string]any{"nodes": []map[string]any{
				{"number": 81, "repository": map[string]string{"nameWithOwner": "o/r"}},
			}}
		}
		repo["issue"] = node
	default:
		g.t.Errorf("unexpected GraphQL query %s", raw)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	g.reply(w, map[string]any{"data": map[string]any{"repository": repo}})
}

func (g *mergeAPI) causeIssue() map[string]any {
	state := "OPEN"
	if g.causeClosed {
		state = "CLOSED"
	}
	return map[string]any{
		"number":           81,
		"state":            state,
		"title":            g.causeTitle,
		"body":             g.causeBody,
		"author":           map[string]any{"__typename": "Bot", "databaseId": 42},
		"issueFieldValues": map[string]any{"nodes": []any{}},
	}
}

func (g *mergeAPI) graphLabels(number int) map[string]any {
	var nodes []map[string]string
	if label := g.labels[number]; label != "" {
		nodes = append(nodes, map[string]string{"name": label})
	}
	return map[string]any{"nodes": nodes}
}

func (g *mergeAPI) visibleComments(number int) []map[string]any {
	return slices.DeleteFunc(slices.Clone(g.comments[number]), func(comment map[string]any) bool {
		return comment["fullDatabaseId"] == strconv.Itoa(g.hiddenComment)
	})
}

func (g *mergeAPI) reply(w http.ResponseWriter, data any) {
	if err := json.NewEncoder(w).Encode(data); err != nil {
		g.t.Logf("write fake GitHub response: %v", err)
	}
}

func runController(t *testing.T, controller *controlplane.Controller) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		controller.Run(ctx)
	}()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func waitFor(t *testing.T, desc string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("never observed %s", desc)
}

func itemPhase(t *testing.T, store *controlplane.Store, phase workitem.Phase) bool {
	t.Helper()
	row, err := store.Get(t.Context(), controlplane.IssueKey(issue))
	if err != nil {
		t.Fatal(err)
	}
	return row.Phase == string(phase)
}

func integrationStore(t *testing.T) *controlplane.Store {
	t.Helper()
	store := openStore(t)
	const config = `
[commands]
check = ["test"]
timeout = "1m"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
[intake]
required_section = "Done when"
`
	if err := store.RecordTarget([]byte(config), strings.Repeat("1", 40)); err != nil {
		t.Fatal(err)
	}
	if err := workitem.RecordPullRequestText(t.Context(), store, issue, prNum, "Title", ""); err != nil {
		t.Fatal(err)
	}
	return store
}

// Rejects wiring that changes the merge row without waking WorkItem to consume
// its outcome or making the hold visible with the real decisions adapter.
func TestControllersShareMergeState(t *testing.T) {
	for _, outcome := range []workitem.Phase{workitem.Done, workitem.SettleRemoval, workitem.WaitMaintainer} {
		t.Run(string(outcome), func(t *testing.T) {
			store := integrationStore(t)
			client, fake := fakeClient(t)
			if outcome == workitem.WaitMaintainer {
				fake.mu.Lock()
				fake.method, fake.title, fake.body = "REBASE", "COMMIT_OR_PR_TITLE", "BLANK"
				fake.mu.Unlock()
			}
			holds, err := decisions.New(store, decisions.NewAppGitHub(client, workitem.Branch), nil, decisions.Config{Prefix: "kindling"})
			if err != nil {
				t.Fatal(err)
			}
			merges, err := NewController(store, client, holds, ready)
			if err != nil {
				t.Fatal(err)
			}
			runController(t, merges)
			waitFor(t, "merge controller's first effect", func() bool {
				fake.mu.Lock()
				defer fake.mu.Unlock()
				if outcome == workitem.WaitMaintainer {
					return fake.labels[issue] == "kindling/action-needed" && fake.labels[prNum] == "kindling/action-needed"
				}
				return fake.enqueues == 1
			})
			cache := github.NewCache(client, nil, nil)
			items, err := workitem.NewController(store, controlplane.NewLeases(store, controlplane.LeaseConfig{}), nil, client, cache, nil, holds, nil)
			if err != nil {
				t.Fatal(err)
			}
			runController(t, items)
			if outcome != workitem.WaitMaintainer {
				waitFor(t, "queued WorkItem", func() bool { return itemPhase(t, store, workitem.Queued) })
				fake.mu.Lock()
				fake.queued = false
				fake.merged = outcome == workitem.Done
				fake.removal.ID = "new-event"
				fake.mu.Unlock()
				if err := RequeueEntries(t.Context(), store); err != nil {
					t.Fatal(err)
				}
			}
			waitFor(t, string(outcome), func() bool { return itemPhase(t, store, outcome) })
			switch outcome {
			case workitem.Done:
				waitFor(t, "merged record", func() bool {
					_, row, err := workitem.LoadMerge(t.Context(), store, controlplane.IssueKey(issue))
					if err != nil {
						t.Fatal(err)
					}
					return row.Phase == workitem.MergeMerged
				})
				waitFor(t, "closed issue", func() bool {
					fake.mu.Lock()
					defer fake.mu.Unlock()
					return fake.closed
				})
			case workitem.SettleRemoval:
				record := mergeRecord(t, store, workitem.MergeRemoved)
				if len(record.Removals) != 1 || record.Removals[0].ID != "new-event" || record.Removals[0].Base != "group-base" ||
					record.Removals[0].Reason != "failed_checks" || record.Removals[0].ActorLogin != "operator" || record.Removals[0].ActorID != 50 ||
					len(record.Removals[0].Checks) != 2 || record.Removals[0].Checks[0].ID != 501 ||
					record.Removals[0].Checks[1].ID != 502 || record.Removals[0].Checks[1].URL != "https://example.com/vm" {
					t.Fatalf("paged removal evidence: %+v", record.Removals)
				}
				fake.mu.Lock()
				fake.head = "revised-head"
				fake.mu.Unlock()
				store.Requeue(controlplane.IssueKey(issue))
				waitFor(t, "next head waiting for checks", func() bool { return itemPhase(t, store, workitem.WaitChecks) })
			case workitem.WaitMaintainer:
				fake.mu.Lock()
				body, count := fake.comments[issue][0]["body"].(string), fake.enqueues
				fake.mu.Unlock()
				for _, setting := range []string{"merge_method", "squash_merge_commit_title", "squash_merge_commit_message"} {
					if count != 0 || !strings.Contains(body, setting) {
						t.Fatalf("enqueues = %d, hold statement = %q", count, body)
					}
				}
			}
			assertNoAttempts(t, store)
		})
	}
}

func setupMergedReviewFollowups(t *testing.T, group string, loseResponse bool) (*controlplane.Store, *mergeAPI, int64, func(filing.Config) func()) {
	t.Helper()
	ctx := t.Context()
	store := integrationStore(t)
	client, api := fakeClient(t)
	key := controlplane.IssueKey(issue)
	cache := github.NewCache(client, nil, nil)
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	admitter := admission.New(cache, client, heads.New(store, client), nil)
	holds, err := decisions.New(store, decisions.NewAppGitHub(client, workitem.Branch), nil, decisions.Config{Prefix: issues.ToolPrefix})
	if err != nil {
		t.Fatal(err)
	}
	groupJSON := "null"
	if group != "" {
		groupJSON = strconv.Quote(group)
	}
	var findings, checks []string
	var dispositions []review.Disposition
	for i := 1; i <= 3; i++ {
		findings = append(findings, fmt.Sprintf(`{
			"question":"defect","at":{"path":"parser%d.go","line":8},"origin":"main","trigger":"ordinary",
			"consequence":"wrong_result","effect":"Empty input is rejected.","on_main":"The parser rejects it.",
			"elsewhere":[],"evidence":"The parser returns an error on empty input.","edit":null,
			"title":"Fix parser %d","done_when":"Parser %d accepts empty input.","carries":null
		}`, i, i, i))
		checks = append(checks, fmt.Sprintf(`{
			"finding":"%d","holds":"yes","reason":"The parser rejects it.","origin":"main","trigger":"ordinary",
			"consequence":"wrong_result","confirmed":[],"duplicate":null,"group":%s
		}`, i, groupJSON))
		dispositions = append(dispositions, review.FollowUp)
	}
	finder := settleReviewAttempt(t, store, "reviewer", "", `{"summary":"Review.","open_decision":null,"findings":[`+strings.Join(findings, ",")+`]}`)
	check := settleReviewAttempt(t, store, "checker", finder.ID, `{"checks":[`+strings.Join(checks, ",")+`]}`)
	if err := workitem.RecordReview(ctx, store, issue, workitem.Review{
		Generation:   finder.Generation,
		PR:           prNum,
		Head:         headA,
		Reviewer:     finder.ID,
		Checker:      check.ID,
		Verdict:      review.Approve,
		Dispositions: dispositions,
	}); err != nil {
		t.Fatal(err)
	}
	api.merged, api.loseCauseResponse = true, loseResponse
	items, err := workitem.NewController(store, leases, nil, client, cache, admitter, holds, nil)
	if err != nil {
		t.Fatal(err)
	}
	stopItems := runController(t, items)
	waitFor(t, "closed WorkItem", func() bool {
		row, err := store.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		var item struct {
			ClosedObserved bool `json:"closed_observed"`
		}
		if err := json.Unmarshal(row.Data, &item); err != nil {
			t.Fatal(err)
		}
		return row.Phase == string(workitem.Done) && item.ClosedObserved
	})
	stopItems()

	startReviews := func(cfg filing.Config) func() {
		filer, err := filing.New(store, client, cache, admitter, holds, cfg)
		if err != nil {
			t.Fatal(err)
		}
		controller, err := workitem.NewReviewController(store, leases, nil, client, cache, admitter, filer)
		if err != nil {
			t.Fatal(err)
		}
		return runController(t, controller)
	}
	return store, api, finder.Generation, startReviews
}

// Rejects losing the filing step at WorkItem closure or creating the grouped
// issue twice after GitHub accepted the POST and lost its response.
func TestMergedReviewFollowupRecoversCreateAfterRestart(t *testing.T) {
	ctx := t.Context()
	store, api, generation, startReviews := setupMergedReviewFollowups(t, "parser", true)
	key := controlplane.IssueKey(issue)
	step := fmt.Sprintf("followups:%d", prNum)
	draftKey := fmt.Sprintf("review-%d-finding-1", generation)
	now := time.Now()
	stopReviews := startReviews(filing.Config{Now: func() time.Time { return now }})
	waitFor(t, "uncertain issue create", func() bool {
		row, err := store.Get(ctx, controlplane.Key{Kind: controlplane.Filing, ID: strconv.Itoa(prNum)})
		if err != nil {
			t.Fatal(err)
		}
		if row.Revision == 0 {
			return false
		}
		var filingRow struct {
			Drafts map[string]struct{ Create github.KeyedCreate }
		}
		if err := json.Unmarshal(row.Data, &filingRow); err != nil {
			t.Fatal(err)
		}
		return filingRow.Drafts[draftKey].Create.Unknown
	})
	stopReviews()
	if recorded, err := store.StepRecorded(ctx, key, step); err != nil || recorded {
		t.Fatalf("uncertain create completed the filing step: %t (error %v)", recorded, err)
	}
	stopReviews = startReviews(filing.Config{Now: func() time.Time { return now.Add(time.Hour) }})
	waitFor(t, "recovered filing", func() bool {
		recorded, err := store.StepRecorded(ctx, key, step)
		if err != nil {
			t.Fatal(err)
		}
		return recorded
	})
	stopReviews()
	api.mu.Lock()
	defer api.mu.Unlock()
	marker, ok := issues.MarkerKey(api.causeBody, issues.ToolPrefix, filing.OriginKind)
	if api.causeCreates != 1 || api.causeLookups != 1 ||
		!strings.Contains(api.causeBody, fmt.Sprintf("Filed from #%d.", prNum)) ||
		!ok || marker != fmt.Sprintf("%d/%s", prNum, draftKey) {
		t.Fatalf("creates = %d, lookups = %d, body = %q", api.causeCreates, api.causeLookups, api.causeBody)
	}
	for i := 1; i <= 3; i++ {
		criterion := fmt.Sprintf("Parser %d accepts empty input.", i)
		site := fmt.Sprintf("parser%d.go:8", i)
		if !strings.Contains(api.causeBody, criterion) || !strings.Contains(api.causeBody, site) {
			t.Fatalf("grouped issue is missing finding %d: %q", i, api.causeBody)
		}
	}
}

// A review batch beyond the filing cap must raise a hold before any create.
func TestMergedReviewFollowupsOverBatchCapRaiseHold(t *testing.T) {
	store, api, _, startReviews := setupMergedReviewFollowups(t, "", false)
	stop := startReviews(filing.Config{MaxBatch: 2})
	waitFor(t, "open filing hold on the home issue", func() bool {
		holds, err := decisions.ListHolds(t.Context(), store)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(holds, func(h decisions.HoldView) bool {
			return h.Number == issue && h.Category == decisions.HoldFiling && h.Phase == "open" &&
				strings.Contains(h.What, "The batch has 3 drafts, above the cap of 2.")
		})
	})
	stop()
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.causeCreates != 0 {
		t.Fatalf("over-cap batch made %d creates", api.causeCreates)
	}
}

func settleReviewAttempt(t *testing.T, store *controlplane.Store, role, finderID, body string) controlplane.AttemptRecord {
	t.Helper()
	ctx := t.Context()
	a, err := store.GrantAttempt(ctx, controlplane.Grant{
		Runner:        "worker",
		WorkItem:      controlplane.IssueKey(issue).ID,
		Role:          role,
		StartHead:     headA,
		BriefPR:       prNum,
		BriefPRHead:   headA,
		ReviewAttempt: finderID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.EndAttempt(ctx, a.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Body: json.RawMessage(body)}); err != nil {
		t.Fatal(err)
	}
	if settled, err := store.SettleApplied(ctx, a.ID); err != nil || !settled {
		t.Fatalf("settle %s = %t (error %v)", role, settled, err)
	}
	return a
}

// Rejects reusing a released hold's cause when the settings still need correction.
func TestWrongSettingsHoldCanBeRaisedAgain(t *testing.T) {
	store := integrationStore(t)
	client, fake := fakeClient(t)
	fake.mu.Lock()
	fake.method = "MERGE"
	fake.mu.Unlock()
	holds, err := decisions.New(store, decisions.NewAppGitHub(client, workitem.Branch), nil, decisions.Config{Prefix: "kindling"})
	if err != nil {
		t.Fatal(err)
	}
	r := reconciler{store: store, repo: client, ready: ready, decisions: holds}
	for range 10 {
		pass(t, r)
	}
	fake.mu.Lock()
	first := fake.labels[issue]
	clear(fake.labels)
	fake.mu.Unlock()
	if first != "kindling/action-needed" {
		t.Fatal("first hold has no label")
	}
	for range 10 {
		pass(t, r)
	}
	record := mergeRecord(t, store, "")
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if record.HoldSequence != 2 || len(fake.comments[issue]) != 2 || fake.labels[issue] != first || fake.enqueues != 0 {
		t.Fatalf("wrong settings did not raise a new hold: %+v, statements %v, labels %v, enqueues %d",
			record, fake.comments[issue], fake.labels, fake.enqueues)
	}
}

// Rejects discarding the cleanup schedule on release, and keeping the
// WorkItem blocked while the released statement or pointer is watched.
func TestReleasedSettingsHoldStillRetiresStrayComments(t *testing.T) {
	for _, target := range []struct {
		name   string
		number int
	}{
		{name: "statement", number: issue},
		{name: "pointer", number: prNum},
	} {
		t.Run(target.name, func(t *testing.T) {
			store := integrationStore(t)
			client, fake := fakeClient(t)
			fake.mu.Lock()
			fake.method = "MERGE"
			fake.loseCommentOn = target.number
			fake.mu.Unlock()

			now := time.Now()
			newDecisions := func() *decisions.Decisions {
				t.Helper()
				service, err := decisions.New(store, decisions.NewAppGitHub(client, workitem.Branch), nil, decisions.Config{
					Prefix: "kindling",
					Now:    func() time.Time { return now },
				})
				if err != nil {
					t.Fatal(err)
				}
				return service
			}
			r := reconciler{store: store, repo: client, ready: ready, decisions: newDecisions()}
			step := func() time.Duration {
				t.Helper()
				after, err := r.reconcile(t.Context(), controlplane.IssueKey(issue))
				if err != nil {
					t.Fatal(err)
				}
				return after
			}
			held := false
			for range 20 {
				after := step()
				fake.mu.Lock()
				held = fake.labels[issue] != "" && fake.labels[prNum] != ""
				fake.mu.Unlock()
				if held {
					break
				}
				now = now.Add(max(after, time.Millisecond))
			}

			fake.mu.Lock()
			count, stray := len(fake.comments[target.number]), fake.hiddenComment
			clear(fake.labels)
			fake.method = "SQUASH"
			fake.mu.Unlock()
			if !held || count != 2 || stray == 0 {
				t.Fatalf("hold raised %t, comments %d, hidden comment %d", held, count, stray)
			}

			delay := step()
			if delay <= 0 {
				t.Fatal("release did not schedule further observations")
			}
			// The next pass can run with a fresh service and must enqueue
			// while the original comment is still hidden.
			r.decisions = newDecisions()
			step()
			mergeRecord(t, store, workitem.MergeQueued)

			fake.mu.Lock()
			fake.hiddenComment = 0
			fake.mu.Unlock()
			now = now.Add(delay)
			step()
			fake.mu.Lock()
			defer fake.mu.Unlock()
			comments := fake.comments[target.number]
			if len(comments) != 1 || comments[0]["fullDatabaseId"] == strconv.Itoa(stray) || fake.enqueues != 1 || len(fake.labels) != 0 {
				t.Fatalf("comments = %v, enqueues = %d, labels = %v", comments, fake.enqueues, fake.labels)
			}
		})
	}
}

type removalFixture struct {
	t        *testing.T
	store    *controlplane.Store
	client   *github.Client
	cache    *github.Cache
	api      *mergeAPI
	now      time.Time
	pacing   *budget.Budget
	admitter *admission.Admitter
}

func startRemovalFixture(t *testing.T) *removalFixture {
	t.Helper()
	client, api := fakeClient(t)
	f := &removalFixture{
		t:      t,
		store:  integrationStore(t),
		client: client,
		api:    api,
		cache:  github.NewCache(client, nil, nil),
		now:    time.Now(),
	}
	f.run(workitem.WaitChecks)
	f.enqueues(1)
	return f
}

func (f *removalFixture) newDecisions(api decisions.GitHub) *decisions.Decisions {
	f.t.Helper()
	if api == nil {
		api = decisions.NewAppGitHub(f.client, workitem.Branch)
	}
	holds, err := decisions.New(f.store, api, nil, decisions.Config{
		Prefix: issues.ToolPrefix,
		Now:    func() time.Time { return f.now },
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return holds
}

func (f *removalFixture) startItems(holds *decisions.Decisions) func() {
	f.t.Helper()
	items, err := workitem.NewController(f.store, controlplane.NewLeases(f.store, controlplane.LeaseConfig{}), nil, f.client, f.cache, admission.New(f.cache, f.client, heads.New(f.store, f.client), nil), holds, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return runController(f.t, items)
}

func (f *removalFixture) equipJudging() {
	f.t.Helper()
	profile := agent.Profile{Harness: "fixture", Model: "judge", Effort: "low"}
	pacing, err := budget.New(f.store, &agent.Config{
		Roles: map[string][]agent.Profile{
			"journey-judge": {profile},
			logread.Role:    {profile},
			"resolver":      {{Harness: "fixture", Model: "resolve", Effort: "low"}},
			"fixer":         {{Harness: "fixture", Model: "repair", Effort: "low"}},
		},
	}, nil, budget.Config{})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.RecordBranchActivity(f.t.Context(), []controlplane.ActivityEntry{{
		ID:      1,
		ActorID: 42,
		Ref:     "refs/heads/" + workitem.Branch(issue),
		After:   headA,
		Type:    controlplane.ActivityPush,
	}}); err != nil {
		f.t.Fatal(err)
	}
	f.pacing = pacing
	f.admitter = admission.New(f.cache, f.client, heads.New(f.store, f.client), nil)
}

func (f *removalFixture) startJudging() (*controlplane.Leases, func()) {
	f.t.Helper()
	holds := f.newDecisions(nil)
	filer, err := filing.New(f.store, f.client, f.cache, f.admitter, holds, filing.Config{})
	if err != nil {
		f.t.Fatal(err)
	}
	leases := controlplane.NewLeases(f.store, controlplane.LeaseConfig{})
	controller, err := workitem.NewController(f.store, leases, f.pacing, f.client, f.cache, f.admitter, holds, filer)
	if err != nil {
		f.t.Fatal(err)
	}
	return leases, runController(f.t, controller)
}

func (f *removalFixture) mergePasses(holds *decisions.Decisions) {
	f.t.Helper()
	// These tests exercise removals and record no approval. Supply the
	// ready head that live readiness would refuse without that approval.
	readiness := func(context.Context, controlplane.Key) (int, string, error) {
		f.api.mu.Lock()
		defer f.api.mu.Unlock()
		return prNum, f.api.head, nil
	}
	r := reconciler{store: f.store, repo: f.client, ready: readiness, decisions: holds}
	for range 3 {
		pass(f.t, r)
	}
}

func (f *removalFixture) run(want workitem.Phase) {
	f.t.Helper()
	holds := f.newDecisions(nil)
	stop := f.startItems(holds)
	waitFor(f.t, string(want), func() bool { return itemPhase(f.t, f.store, want) })
	if want == workitem.WaitMaintainer {
		waitFor(f.t, "open removal hold", func() bool {
			views, err := decisions.ListHolds(f.t.Context(), f.store)
			if err != nil {
				f.t.Fatal(err)
			}
			return slices.ContainsFunc(views, func(view decisions.HoldView) bool {
				return view.Number == issue && view.Category == decisions.HoldQueueRemoval && view.Phase == "open"
			})
		})
	}
	stop()
	if want == workitem.WaitMaintainer {
		f.api.mu.Lock()
		labelled := f.api.labels[issue] == issues.ActionNeededLabel && f.api.labels[prNum] == issues.ActionNeededLabel
		f.api.mu.Unlock()
		if !labelled {
			f.t.Fatal("open hold did not label both the issue and the pull request")
		}
	}
	key := controlplane.IssueKey(issue)
	row, err := f.store.Get(f.t.Context(), key)
	if err != nil || row.Phase != string(want) {
		f.t.Fatalf("phase = %q, want %q, error %v", row.Phase, want, err)
	}
	if row.Phase == string(workitem.WaitChecks) {
		_, err := f.store.Write(f.t.Context(), key, controlplane.Change{
			ExpectedRevision: row.Revision,
			Data:             row.Data,
			Phase:            string(workitem.ReadyToMerge),
			Cause:            "checks and nits settled",
		})
		if err != nil {
			f.t.Fatal(err)
		}
	}
	f.mergePasses(holds)
}

func (f *removalFixture) remove(event queue.RemovalEvent) {
	f.t.Helper()
	f.api.mu.Lock()
	f.api.queued, f.api.removal = false, event
	f.api.mu.Unlock()
	f.mergePasses(f.newDecisions(nil))
	mergeRecord(f.t, f.store, workitem.MergeRemoved)
}

func (f *removalFixture) removeLabels() {
	f.api.mu.Lock()
	clear(f.api.labels)
	f.api.mu.Unlock()
	f.cache.InvalidateIssue(issue)
	f.store.Requeue(controlplane.IssueKey(issue))
}

func (f *removalFixture) enqueues(want int) {
	f.t.Helper()
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	if f.api.enqueues != want {
		f.t.Fatalf("enqueues = %d, want %d", f.api.enqueues, want)
	}
}

func (f *removalFixture) removal(id, want string) workitem.MergeRemoval {
	f.t.Helper()
	key := controlplane.IssueKey(issue)
	record, _, err := workitem.LoadMerge(f.t.Context(), f.store, key)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, removal := range record.Removals {
		if removal.ID == id {
			if removal.Settled != want {
				f.t.Fatalf("removal %s = %+v, want settlement %q", id, removal, want)
			}
			return removal
		}
	}
	f.t.Fatalf("no removal for event %s", id)
	return workitem.MergeRemoval{}
}

func (f *removalFixture) statement(want string) {
	f.t.Helper()
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	comments := f.api.comments[issue]
	if len(comments) != 1 || !strings.Contains(comments[0]["body"].(string), want) {
		f.t.Fatalf("issue comments = %v, want one statement containing %q", comments, want)
	}
}

type pausedHoldLookup struct{ decisions.GitHub }

func (pausedHoldLookup) OpenPullRequest(context.Context, int) (int, error) {
	return 0, errors.New("hold lookup paused until restart")
}

func (f *removalFixture) pauseAfterStatementDecided(eventID string) decisions.HoldRequest {
	f.t.Helper()
	stop := f.startItems(f.newDecisions(pausedHoldLookup{decisions.NewAppGitHub(f.client, workitem.Branch)}))
	waitFor(f.t, "hold pending on the removal", func() bool { return itemPhase(f.t, f.store, workitem.WaitMaintainer) })
	stop()
	removal := f.removal(eventID, "")
	if removal.Hold == "" {
		f.t.Fatal("removal has no recorded hold text")
	}
	return decisions.HoldRequest{Number: issue, Category: decisions.HoldQueueRemoval, Cause: url.PathEscape(eventID), What: removal.Hold}
}

func (f *removalFixture) stepHold(holds *decisions.Decisions, request decisions.HoldRequest, want decisions.HoldState) time.Duration {
	f.t.Helper()
	state, after, err := holds.Hold(f.t.Context(), request)
	if err != nil || state != want {
		f.t.Fatalf("hold state = %q, want %q, error %v", state, want, err)
	}
	return after
}

// Rejects comparing logins, using a raw event ID as the key, and repeating
// the statement, settlement, or enqueue after a restart at a hold checkpoint.
func TestManualRemovalSettlesAfterRestart(t *testing.T) {
	f := startRemovalFixture(t)
	event := queue.RemovalEvent{ID: "manual/1", Reason: "manual", ActorID: 50, ActorLogin: "seter[bot]"}
	f.remove(event)
	request := f.pauseAfterStatementDecided(event.ID)
	holds := f.newDecisions(nil)
	f.stepHold(holds, request, decisions.Held) // Restart after deciding the statement text.
	f.stepHold(holds, request, decisions.Held) // Stop after posting the statement.
	f.statement("`seter[bot]` manually removed")
	f.run(workitem.WaitMaintainer)
	f.enqueues(1)
	f.removeLabels()
	f.stepHold(f.newDecisions(nil), request, decisions.Released) // Stop before recording settlement.
	f.removal(event.ID, "")
	f.mergePasses(f.newDecisions(nil))
	f.enqueues(1)
	f.run(workitem.WaitChecks)
	f.removal(event.ID, "maintainer-release")
	f.run(workitem.Queued)
	f.enqueues(2)
	f.statement("`seter[bot]` manually removed")
	key := controlplane.Key{Kind: controlplane.Merge, ID: controlplane.IssueKey(issue).ID}
	events, err := f.store.Events(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	settled := slices.DeleteFunc(events, func(event controlplane.Event) bool {
		return !strings.Contains(event.Cause, "removal settled")
	})
	if len(settled) != 1 {
		t.Fatalf("settlement events = %v, want one", settled)
	}
}

// Rejects stepping holds only for the current head, and losing the hold when
// GitHub provides no readable actor.
func TestUnknownRemovalActorHoldSurvivesHeadChange(t *testing.T) {
	f := startRemovalFixture(t)
	event := queue.RemovalEvent{ID: "unknown-actor", Reason: "manual"}
	f.remove(event)
	f.run(workitem.WaitMaintainer)
	f.statement("the actor is unknown")
	f.api.mu.Lock()
	f.api.head = "revised-head"
	f.api.mu.Unlock()
	f.run(workitem.WaitMaintainer)
	f.enqueues(1)
	f.removeLabels()
	f.run(workitem.WaitChecks)
	f.removal(event.ID, "maintainer-release")
	f.run(workitem.Queued)
	f.enqueues(2)
}

// Rejects treating a GitHub event ID as a settlement checkpoint for another
// event, whether the prefixed ID arrives before or after the unprefixed ID.
func TestRemovalIDsCannotMaskAnotherEventOrSettlement(t *testing.T) {
	for _, test := range []struct{ name, first, second string }{
		{"prefixed ID second", "event", "settled:event"},
		{"prefixed ID first", "settled:event", "event"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := startRemovalFixture(t)
			f.remove(queue.RemovalEvent{ID: test.first, Reason: "unlisted"})
			f.run(workitem.WaitChecks)
			f.removal(test.first, "retry")
			f.enqueues(2)

			f.remove(queue.RemovalEvent{ID: test.second, Reason: "manual", ActorLogin: "operator"})
			f.run(workitem.WaitMaintainer)
			f.removal(test.second, "")
			f.statement("`operator` manually removed")
			f.enqueues(2)
			f.removeLabels()
			f.run(workitem.WaitChecks)
			f.removal(test.second, "maintainer-release")
			f.run(workitem.Queued)
			f.enqueues(3)
		})
	}
}

// Rejects counting a manual removal against the unlisted retry, reusing the
// retry on the same head, or carrying its limit forward to a new head.
func TestUnlistedRemovalRetriesPerHead(t *testing.T) {
	f := startRemovalFixture(t)
	f.remove(queue.RemovalEvent{ID: "app-removal", Reason: "manual", ActorID: 42, ActorLogin: "former-app-login"})
	f.run(workitem.WaitChecks)
	f.removal("app-removal", "app")
	f.enqueues(2)
	f.remove(queue.RemovalEvent{ID: "first-unlisted"})
	f.run(workitem.WaitChecks)
	f.removal("first-unlisted", "retry")
	f.run(workitem.Queued)
	f.enqueues(3)
	f.remove(queue.RemovalEvent{ID: "second-unlisted", Reason: "new_reason"})
	f.run(workitem.WaitMaintainer)
	f.removal("second-unlisted", "")
	f.enqueues(3)
	f.statement("with reason `new_reason`")
	f.removeLabels()
	f.run(workitem.WaitChecks)
	f.removal("second-unlisted", "maintainer-release")
	f.enqueues(4)
	f.remove(queue.RemovalEvent{ID: "third-unlisted"})
	f.run(workitem.WaitMaintainer)
	f.enqueues(4)
	f.api.mu.Lock()
	comments := f.api.comments[issue]
	f.api.head = "revised-head"
	f.api.mu.Unlock()
	if len(comments) != 2 || !strings.Contains(comments[1]["body"].(string), "gave no reason") {
		t.Fatalf("issue comments = %v, want a separate statement for the missing reason", comments)
	}
	f.removeLabels()
	f.run(workitem.WaitChecks)
	f.enqueues(5)
	f.remove(queue.RemovalEvent{ID: "first-unlisted-on-new-head", Reason: "new_reason"})
	f.run(workitem.WaitChecks)
	f.removal("first-unlisted-on-new-head", "retry")
	f.run(workitem.Queued)
	f.enqueues(6)
}

// Rejects settling by head, retrying, or requesting a hold for removals that
// need a judge or rebase, after a completed and a restarted pass.
func TestJudgedRemovalStaysUnsettled(t *testing.T) {
	for _, reason := range []string{"merge_conflict", "failed_checks", "checks_timed_out"} {
		t.Run(reason, func(t *testing.T) {
			f := startRemovalFixture(t)
			f.remove(queue.RemovalEvent{ID: "first-removal", Reason: "unlisted"})
			f.run(workitem.WaitChecks)
			f.removal("first-removal", "retry")
			f.enqueues(2)
			f.equipJudging()
			f.remove(queue.RemovalEvent{ID: "second-removal", Reason: reason})

			ctx := t.Context()
			key := controlplane.IssueKey(issue)
			_, stop := f.startJudging()
			waitFor(t, "generation 1 removal intent", func() bool {
				record, _, err := workitem.LoadMerge(ctx, f.store, key)
				if err != nil {
					t.Fatal(err)
				}
				return slices.ContainsFunc(record.Removals, func(removal workitem.MergeRemoval) bool {
					if removal.ID != "second-removal" {
						return false
					}
					if reason == "merge_conflict" {
						return removal.RebaseGeneration == 1
					}
					return removal.JudgeGeneration == 1
				})
			})
			// Discard the first lease queue so only replay can grant the job.
			stop()

			leases, stop := f.startJudging()
			report := controlplane.SyncReport{
				Labels:    []string{"fixture"},
				FreeSlots: map[string]int{"agent": 1, "build": 1},
			}
			var grants []controlplane.LeaseGrant
			waitFor(t, "replayed removal lease", func() bool {
				answer, err := leases.Sync(ctx, "worker", report)
				if err != nil {
					t.Fatal(err)
				}
				grants = answer.Granted
				return len(grants) != 0
			})
			stop()
			if len(grants) != 1 {
				t.Fatalf("replay granted %d leases, want 1", len(grants))
			}
			grant := grants[0]
			if grant.Generation != 1 {
				t.Fatalf("replayed grant generation = %d, want 1", grant.Generation)
			}
			if reason == "merge_conflict" {
				if grant.Kind() != controlplane.KindRebase {
					t.Fatalf("replayed grant kind = %q, want %q", grant.Kind(), controlplane.KindRebase)
				}
				rebase, ok := grant.Inputs.(controlplane.RebaseInputs)
				if !ok || len(rebase.Turns) != 2 ||
					rebase.Turns[0].Role != "resolver" || rebase.Turns[0].Profile != "fixture/resolve/low" ||
					rebase.Turns[1].Role != "fixer" || rebase.Turns[1].Profile != "fixture/repair/low" {
					t.Fatalf("replayed rebase inputs = %+v, want resolver and fixer grants", grant.Inputs)
				}
			} else if grant.Role != "journey-judge" {
				t.Fatalf("replayed grant role = %q, want journey-judge", grant.Role)
			}

			if !itemPhase(t, f.store, workitem.SettleRemoval) {
				t.Fatalf("work item left %s", workitem.SettleRemoval)
			}
			if removal := f.removal("second-removal", ""); removal.Hold != "" {
				t.Fatalf("judged removal has pending hold %q", removal.Hold)
			}
			f.enqueues(2)
			views, err := decisions.ListHolds(ctx, f.store)
			if err != nil {
				t.Fatal(err)
			}
			for _, view := range views {
				if view.Number == issue && view.Category == decisions.HoldQueueRemoval {
					t.Fatalf("unexpected queue removal hold: %+v", view)
				}
			}
			f.api.mu.Lock()
			issueLabel, prLabel := f.api.labels[issue], f.api.labels[prNum]
			f.api.mu.Unlock()
			if issueLabel == issues.ActionNeededLabel || prLabel == issues.ActionNeededLabel {
				t.Fatalf("unexpected action-needed label on issue or pull request: %q, %q", issueLabel, prLabel)
			}
			attempts, err := f.store.WorkItemAttempts(ctx, key.ID)
			if err != nil || len(attempts) != 1 || attempts[0].ID != grant.ID || attempts[0].Generation != 1 {
				t.Fatalf("attempts = %+v, want only the generation 1 grant %q, error = %v", attempts, grant.ID, err)
			}
		})
	}
}

// Rejects dropping check IDs, sharing readers across jobs, briefing the judge
// with log tails, and retrying while a real GitHub dependency is open.
// Restarts also exercise intake and enqueue deduplication.
func TestJudgedRemovalsFileAndReuseCauseBeforeReenqueue(t *testing.T) {
	f := startRemovalFixture(t)
	f.equipJudging()
	ctx := t.Context()
	key := controlplane.IssueKey(issue)
	submit := func(id, reason, verdict string) func() {
		t.Helper()
		f.remove(queue.RemovalEvent{ID: id, Reason: reason, Group: "group-commit"})
		leases, stop := f.startJudging()
		report := controlplane.SyncReport{Labels: []string{"fixture"}, FreeSlots: map[string]int{"agent": 1}}
		readerJobs := make(map[int]bool)
		for {
			var grant controlplane.LeaseGrant
			waitFor(t, "removal evidence lease", func() bool {
				answer, err := leases.Sync(ctx, "worker", report)
				if err != nil {
					t.Fatal(err)
				}
				if len(answer.Granted) == 0 {
					return false
				}
				if len(answer.Granted) != 1 {
					t.Fatalf("granted %d leases, want 1", len(answer.Granted))
				}
				grant = answer.Granted[0]
				return true
			})
			var body string
			switch grant.Role {
			case logread.Role:
				log := string(grant.Files["log.txt"])
				ci := strings.Contains(log, "\n2: "+ciLogMarker+"\n")
				vm := strings.Contains(log, "\n2: "+vmLogMarker+"\n")
				if ci == vm {
					t.Fatalf("reader log must contain exactly one job marker on line 2: %q", log)
				}
				job := 501
				if vm {
					job = 502
				}
				if readerJobs[job] {
					t.Fatalf("second reader for job %d", job)
				}
				readerJobs[job] = true
				body = `{"lines":["2"]}`
			case "journey-judge":
				if !readerJobs[501] || !readerJobs[502] {
					t.Fatalf("reader jobs before judge = %v, want 501 and 502", readerJobs)
				}
				if !strings.Contains(grant.Brief, ciLogMarker) || !strings.Contains(grant.Brief, vmLogMarker) ||
					strings.Contains(grant.Brief, "Job log unavailable.") {
					t.Fatalf("judge brief must include both reader excerpts: %s", grant.Brief)
				}
				body = fmt.Sprintf(`{"judgements":[{"surprise":"1","answer":%q,"reason":"Runner stopped accepting jobs.","calls":[]},{"surprise":"2","answer":%q,"reason":"Same runner outage.","calls":[]}],"cause":{"title":"Restore the CI runner","body":"The CI runner stopped accepting jobs.\n\n**Done when:** The CI runner accepts jobs again."}}`, verdict, verdict)
			default:
				t.Fatalf("unexpected grant: %+v", grant)
			}
			stop()
			report.Attempts = []controlplane.AttemptReport{{
				ID:         grant.ID,
				Generation: grant.Generation,
				Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeDone, Body: json.RawMessage(body)},
			}}
			if _, err := leases.Sync(ctx, "worker", report); err != nil {
				t.Fatal(err)
			}
			report.Attempts = nil
			leases, stop = f.startJudging()
			if grant.Role == "journey-judge" {
				return stop
			}
		}
	}

	stop := submit("first-check-failure", "failed_checks", "flake")
	waitFor(t, "first settlement", func() bool { return itemPhase(t, f.store, workitem.WaitChecks) })
	stop()
	if got := f.removal("first-check-failure", "retry"); got.Cause != 81 {
		t.Fatalf("first cause = #%d", got.Cause)
	}
	f.run(workitem.WaitChecks)
	f.run(workitem.Queued)
	f.enqueues(2)

	stop = submit("second-check-failure", "checks_timed_out", "environment")
	waitFor(t, "recorded cause link", func() bool {
		record, _, err := workitem.LoadMerge(ctx, f.store, key)
		if err != nil {
			t.Fatal(err)
		}
		return record.Removals[1].CauseLinked
	})
	stop()
	f.run(workitem.SettleRemoval)
	f.enqueues(2)
	if got := f.removal("second-check-failure", ""); got.Cause != 81 || !got.CauseLinked {
		t.Fatalf("second cause = %+v", got)
	}
	f.api.mu.Lock()
	f.api.causeClosed = true
	creates, links := f.api.causeCreates, f.api.blockerWrites
	f.api.mu.Unlock()
	if creates != 1 || links != 1 {
		t.Fatalf("issue creates = %d, blocker writes = %d", creates, links)
	}
	f.cache.InvalidateIssue(81)
	f.run(workitem.WaitChecks)
	f.removal("second-check-failure", "cause-closed")
	f.run(workitem.Queued)
	f.enqueues(3)
	attempts, err := f.store.WorkItemAttempts(ctx, key.ID)
	if err != nil {
		t.Fatal(err)
	}
	roles := make(map[string]int)
	for _, attempt := range attempts {
		roles[attempt.Role]++
	}
	if len(attempts) != 6 || roles[logread.Role] != 4 || roles["journey-judge"] != 2 {
		t.Fatalf("attempt counts by role = %v, want 4 log readers and 2 judges", roles)
	}
	f.api.mu.Lock()
	ciReads, vmReads := f.api.jobLogReads["501"], f.api.jobLogReads["502"]
	f.api.queued, f.api.merged = false, true
	f.api.mu.Unlock()
	if ciReads == 0 || vmReads == 0 {
		t.Fatalf("job log requests = 501:%d, 502:%d, want both jobs read", ciReads, vmReads)
	}
	f.mergePasses(f.newDecisions(nil))
	heads, err := workitem.MergeMeasures(f.store)(ctx)
	if err != nil || len(heads) != 1 {
		t.Fatalf("merge figures input = %+v, error = %v", heads, err)
	}
	head := heads[0]
	if head.Ready.IsZero() || !head.Merged.After(head.Ready) || head.Enqueues != 3 || len(head.Removals) != 2 {
		t.Fatalf("recorded merge figures input = %+v", head)
	}
	for i, verdict := range []string{"flake", "environment"} {
		if removal := head.Removals[i]; removal.At.IsZero() || removal.Verdict != verdict {
			t.Fatalf("recorded removal = %+v, want %s with observation time", removal, verdict)
		}
	}
}

// Rejects discarding the cleanup schedule when a removal hold is released.
func TestReleasedRemovalHoldStillRetiresStrayComment(t *testing.T) {
	f := startRemovalFixture(t)
	event := queue.RemovalEvent{ID: "removal", Reason: "manual"}
	f.remove(event)
	request := f.pauseAfterStatementDecided(event.ID)
	f.api.mu.Lock()
	f.api.loseCommentOn = issue
	f.api.mu.Unlock()
	holds := f.newDecisions(nil)
	var stray int
	for range 20 {
		after := f.stepHold(holds, request, decisions.Held)
		f.api.mu.Lock()
		held := f.api.labels[prNum] == issues.ActionNeededLabel
		stray = f.api.hiddenComment
		f.api.mu.Unlock()
		if held {
			break
		}
		f.now = f.now.Add(max(after, time.Millisecond))
	}
	f.run(workitem.WaitMaintainer)
	if stray == 0 {
		t.Fatal("no stray comment was created")
	}
	f.removeLabels()
	f.run(workitem.WaitChecks)
	if !f.removal(event.ID, "maintainer-release").WatchHold {
		t.Fatal("release discarded the comment watch")
	}
	f.enqueues(2)
	f.api.mu.Lock()
	f.api.hiddenComment = 0
	f.api.mu.Unlock()
	// Ask the released Decision when its next observation is due, then let
	// a restarted WorkItem controller perform it from the saved watch flag.
	f.now = f.now.Add(f.stepHold(f.newDecisions(nil), request, decisions.Released))
	stop := f.startItems(f.newDecisions(nil))
	waitFor(t, "stray statement retired", func() bool {
		f.api.mu.Lock()
		defer f.api.mu.Unlock()
		comments := f.api.comments[issue]
		return len(comments) == 1 && comments[0]["fullDatabaseId"] != strconv.Itoa(stray)
	})
	stop()
	f.now = f.now.Add(2 * time.Hour)
	stop = f.startItems(f.newDecisions(nil))
	waitFor(t, "comment watch finished", func() bool { return !f.removal(event.ID, "maintainer-release").WatchHold })
	stop()
	f.enqueues(2)
}
