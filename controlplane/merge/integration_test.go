package merge

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
)

type mergeAPI struct {
	t           *testing.T
	mu          sync.Mutex
	url, head   string
	method      string
	title, body string
	queued      bool
	merged      bool
	closed      bool
	removal     string
	enqueues    int
	labels      map[int]string
	comments    map[int][]map[string]any
	nextComment int

	loseCommentOn int
	hiddenComment int
}

func fakeClient(t *testing.T) (*github.Client, *mergeAPI) {
	t.Helper()
	fake := &mergeAPI{
		t: t, head: headA, method: "SQUASH", title: "PR_TITLE", body: "PR_BODY", removal: "earlier",
		labels: make(map[int]string), comments: make(map[int][]map[string]any),
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	fake.url = server.URL
	client, err := github.NewClient(server.URL, "o/r", "42", pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key),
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
	case "/graphql":
		g.graph(w, raw)
	case "/repos/o/r/issues/7":
		if r.Method != http.MethodPatch || !strings.Contains(string(raw), `"state":"closed"`) {
			g.t.Errorf("unexpected issue write %s %s", r.Method, raw)
		}
		g.closed = true
		g.reply(w, nil)
	case "/repos/o/r/issues/7/comments", "/repos/o/r/issues/24/comments":
		number := itemNumber(r)
		var body struct{ Body string }
		if r.Method != http.MethodPost || json.Unmarshal(raw, &body) != nil {
			g.t.Errorf("unexpected comment write %s %s", r.Method, raw)
		}
		g.nextComment++
		g.comments[number] = append(g.comments[number], map[string]any{
			"fullDatabaseId": strconv.Itoa(g.nextComment), "body": body.Body,
			"url":    fmt.Sprintf("https://example.com/comment/%d", g.nextComment),
			"author": map[string]any{"__typename": "Bot", "databaseId": 42},
		})
		if number == g.loseCommentOn {
			g.loseCommentOn = 0
			g.hiddenComment = g.nextComment
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		g.reply(w, map[string]int{"id": g.nextComment})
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
	case "/repos/o/r/commits/group-commit/check-runs":
		if r.URL.Query().Get("filter") != "all" {
			g.t.Error("check runs must include all conclusions")
		}
		if r.URL.Query().Get("page") == "2" {
			g.reply(w, map[string]any{"check_runs": []map[string]string{
				{"name": "VM", "details_url": "https://example.com/vm", "conclusion": "timed_out"},
			}})
		} else {
			w.Header().Set("Link", "<"+g.url+r.URL.RequestURI()+"&page=2>; rel=\"next\"")
			g.reply(w, map[string]any{"check_runs": []map[string]string{
				{"name": "CI", "html_url": "https://example.com/ci", "conclusion": "failure"},
				{"name": "Build", "conclusion": "success"},
			}})
		}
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
		"number": prNum, "id": "PR-node", "title": "Title", "body": "", "baseRefName": "main",
		"headRefOid": g.head, "headRefName": workitem.Branch(issue), "merged": g.merged, "state": state,
		"isInMergeQueue": g.queued,
	}
	repo := make(map[string]any)
	switch {
	case strings.HasPrefix(in.Query, "mutation Enqueue"):
		if in.Variables.ID != "PR-node" || in.Variables.Head != headA ||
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
			"mergeQueue { configuration { mergeMethod } }", "last: 1", "id reason beforeCommit { oid }",
			"actor { login ... on User { databaseId } ... on Bot { databaseId } }",
		} {
			if !strings.Contains(query, required) {
				g.t.Errorf("merge snapshot missing %q", required)
			}
		}
		timestamp := "2026-12-12T11:00:00Z"
		if g.removal != "earlier" {
			// Identity is authoritative even when the new event's clock is earlier.
			timestamp = "2026-12-12T10:00:00Z"
		}
		pr["timelineItems"] = map[string]any{"nodes": []map[string]any{{
			"id": g.removal, "reason": "failed_checks", "createdAt": timestamp,
			"beforeCommit": map[string]string{"oid": "group-commit"},
			"actor":        map[string]any{"login": "operator", "databaseId": 50},
		}}}
		repo["pullRequest"] = pr
		repo["defaultBranchRef"] = map[string]string{"name": "main"}
		repo["squashMergeCommitTitle"], repo["squashMergeCommitMessage"] = g.title, g.body
		repo["mergeQueue"] = map[string]any{"configuration": map[string]string{"mergeMethod": g.method}}
	case strings.HasPrefix(in.Query, "query BranchPRs"):
		repo["pullRequests"] = map[string]any{"nodes": []any{pr}}
	case strings.HasPrefix(in.Query, "query IssueComments"):
		if in.Variables.Number == issue {
			repo["issue"] = map[string]any{"comments": map[string]any{"nodes": g.visibleComments(issue)}}
		}
	case strings.HasPrefix(in.Query, "query PRComments"):
		repo["pullRequest"] = map[string]any{"comments": map[string]any{"nodes": g.visibleComments(prNum)}}
	case strings.HasPrefix(in.Query, "query Issue("):
		issueState := "OPEN"
		if g.closed {
			issueState = "CLOSED"
		}
		repo["issue"] = map[string]any{"number": issue, "state": issueState}
	default:
		g.t.Errorf("unexpected GraphQL query %s", raw)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	g.reply(w, map[string]any{"data": map[string]any{"repository": repo}})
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

func runController(t *testing.T, controller *controlplane.Controller) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		controller.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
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
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
priorities = ["p0"]
area_prefix = "area/"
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
			items, err := workitem.NewController(store, controlplane.NewLeases(store, controlplane.LeaseConfig{}), client, cache, nil)
			if err != nil {
				t.Fatal(err)
			}
			runController(t, items)
			if outcome != workitem.WaitMaintainer {
				waitFor(t, "queued WorkItem", func() bool { return itemPhase(t, store, workitem.Queued) })
				fake.mu.Lock()
				fake.queued = false
				fake.merged = outcome == workitem.Done
				fake.removal = "new-event"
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
					len(record.Removals[0].Checks) != 2 || record.Removals[0].Checks[1].URL != "https://example.com/vm" {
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
					Prefix: "kindling", Now: func() time.Time { return now },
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
