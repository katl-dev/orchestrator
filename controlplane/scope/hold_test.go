package scope_test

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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/controlplane/scope"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/issues"
)

type openSnapshot struct {
	*github.Cache
	open []github.Issue
}

func (s *openSnapshot) OpenIssues() []github.Issue { return s.open }
func (s *openSnapshot) HasResynced() bool          { return true }

func (s *openSnapshot) IssueFields() ([]issues.SingleSelectField, bool) {
	return scope.CompleteFields(), true
}

// Reject gating the planner's lease on a hold that only pauses admission.
func TestScopeHoldPausesAdmissionWhileWorkItemGetsPlannerLease(t *testing.T) {
	store := scope.RecordedStore(t, "")
	var actor atomic.Int64
	client := holdClient(t, &actor, nil)
	cache := github.NewCache(client, nil, nil)
	admitter := admission.New(cache, client, heads.New(store, client), []int64{scope.TestMaintainerID})
	source := &openSnapshot{Cache: cache, open: []github.Issue{{Number: 1}}}
	pass := scope.NewTestPass(t, store, source, admitter, client)

	actor.Store(12)
	pass()
	if scope.WorkItem(t, store, 1).Phase != "admitted" {
		t.Fatal("the outsider's label prevented initial admission")
	}

	actor.Store(scope.TestMaintainerID)
	cache.InvalidateIssue(scope.TestControlNumber)
	source.open = append(source.open, github.Issue{Number: 2})
	wakes := 0
	unsubscribe := store.Subscribe(func(key controlplane.Key) {
		if key == controlplane.IssueKey(2) {
			wakes++
		}
	})
	for range 2 {
		pass()
	}
	unsubscribe()
	fact := store.Dependencies(2)
	if scope.WorkItem(t, store, 2).Revision != 0 || !fact.Selected || fact.Waiting || wakes != 2 {
		t.Fatalf("paused admission selection = %+v, wake-ups = %d", fact, wakes)
	}
	order, published := store.WorkOrder()
	if !published || len(order) != 2 || order[0].Number != 1 || order[1].Number != 2 {
		t.Fatalf("paused work order = %+v, published = %t, want #1 then #2", order, published)
	}

	pacing, err := budget.New(store, &agent.Config{
		Roles:  map[string][]agent.Profile{"planner": {{Harness: "fixture", Model: "plan", Effort: "high"}}},
		Models: map[string]string{"fixture/plan": "plan-model"},
		Prices: map[string]agent.Price{"plan-model": {Input: 1}},
		Pools:  map[string]agent.Pool{"plan-pool": {Harness: "fixture"}},
	}, nil, budget.Config{})
	if err != nil {
		t.Fatal(err)
	}
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{Admit: pacing.Admits})
	holds, err := decisions.New(store, decisions.NewAppGitHub(client, workitem.Branch), nil, decisions.Config{Prefix: "kindling"})
	if err != nil {
		t.Fatal(err)
	}
	controller, err := workitem.NewController(store, leases, pacing, client, cache, admitter, holds, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		controller.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		reply, err := leases.Sync(ctx, "runner", controlplane.SyncReport{
			Labels:    []string{"fixture"},
			FreeSlots: map[string]int{"agent": 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(reply.Granted) != 0 {
			grant := reply.Granted[0]
			if len(reply.Granted) != 1 || grant.Role != "planner" || grant.WorkItem != "1" {
				t.Fatalf("grants during hold = %+v, want the planner for #1", reply.Granted)
			}
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("the WorkItem controller did not dispatch the admitted item's planner")
		}
	}

	actor.Store(0)
	cache.InvalidateIssue(scope.TestControlNumber)
	pass()
	if scope.WorkItem(t, store, 2).Revision == 0 {
		t.Fatal("removing the hold did not resume admission")
	}
}

func holdClient(t *testing.T, actor *atomic.Int64, repositoryQuery func(string) (string, bool)) *github.Client {
	t.Helper()
	var commentMu sync.Mutex
	comments := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body string
		switch r.URL.Path {
		case "/repos/o/r/installation":
			body = `{"id":123}`
		case "/app/installations/123/access_tokens":
			body = fmt.Sprintf(`{"token":"token","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		case "/app":
			body = `{"id":42,"slug":"seter"}`
		case "/users/seter[bot]":
			body = fmt.Sprintf(`{"id":%d}`, scope.TestAppID)
		case "/graphql":
			var req struct {
				Query     string
				Variables struct{ Number int }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			var data string
			if repositoryQuery != nil {
				if result, ok := repositoryQuery(req.Query); ok {
					if _, err := io.WriteString(w, `{"data":{"repository":{`+result+`}}}`); err != nil {
						t.Errorf("write fake GitHub response: %v", err)
					}
					return
				}
			}
			switch {
			case strings.HasPrefix(req.Query, "query Issue("):
				n := req.Variables.Number
				data = fmt.Sprintf(`"issue":{"number":%d,"state":"OPEN","title":"Work","body":"Work description","issueFieldValues":{"nodes":[]},"author":{"__typename":"User","databaseId":%d}`, n, scope.TestMaintainerID)
				if id := actor.Load(); n == scope.TestControlNumber && id != 0 {
					data += fmt.Sprintf(`,"labels":{"nodes":[{"name":"KINDLING/Action-Needed"}]},
						"timelineItems":{"nodes":[{"label":{"name":"KINDLING/Action-Needed"},
						"actor":{"__typename":"User","databaseId":%d},"createdAt":"2026-12-01T01:00:00Z"}]}`, id)
				}
				data += "}"
			case strings.HasPrefix(req.Query, "query IssueComments("):
				data = `"issue":{"comments":{"nodes":[]}}`
			case strings.HasPrefix(req.Query, "query BranchPRs("):
				data = `"pullRequests":{"nodes":[]}`
			default:
				t.Errorf("unexpected GraphQL query %s", req.Query)
				http.Error(w, "unexpected query", http.StatusBadRequest)
				return
			}
			body = `{"data":{"repository":{` + data + `}}}`
		default:
			if strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/") {
				commentMu.Lock()
				defer commentMu.Unlock()
				var text struct{ Body string }
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
					if err := json.NewDecoder(r.Body).Decode(&text); err != nil {
						t.Error(err)
						http.Error(w, "invalid comment", http.StatusBadRequest)
						return
					}
					id := fmt.Sprint(len(comments) + 100)
					comments[id] = text.Body
					body = fmt.Sprintf(`{"id":%s}`, id)
				case strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/comments/"):
					id := strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues/comments/")
					if saved, ok := comments[id]; ok {
						if r.Method == http.MethodPatch {
							if err := json.NewDecoder(r.Body).Decode(&text); err != nil {
								t.Error(err)
								http.Error(w, "invalid comment", http.StatusBadRequest)
								return
							}
							saved = text.Body
							comments[id] = saved
						}
						body = fmt.Sprintf(`{"id":%s,"body":%q,"user":{"id":%d}}`, id, saved, scope.TestAppID)
					}
				}
			}
			if body == "" {
				t.Errorf("unexpected GitHub path %s", r.URL.Path)
				http.NotFound(w, r)
				return
			}
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write fake GitHub response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	client, err := github.NewClient(server.URL, scope.TestRepository, "42",
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	if err != nil {
		t.Fatal(err)
	}
	return client
}
