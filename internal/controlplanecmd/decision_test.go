package controlplanecmd

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

// Reject service wiring that leaves the Decisions used by controllers without
// an Asker or gives the Asker a different lease scheduler.
func TestDecisionServiceWiring(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "seter.db")
	if _, err := controlplane.Init(ctx, path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(ctx, path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	targetConfig, err := os.ReadFile("../../target/testdata/example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordTarget(targetConfig, "default-head"); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var comments []map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		var response any
		switch r.Method + " " + r.URL.Path {
		case "GET /app":
			response = map[string]string{"slug": "seter-test"}
		case "GET /repos/o/r/installation":
			response = map[string]int{"id": 1}
		case "POST /app/installations/1/access_tokens":
			response = map[string]any{"token": "fake-token", "expires_at": time.Now().Add(time.Hour)}
		case "GET /users/seter-test[bot]":
			response = map[string]int{"id": 42}
		case "POST /repos/o/r/issues/7/comments":
			var payload struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			id := len(comments) + 1
			comments = append(comments, map[string]any{
				"fullDatabaseId": id,
				"body":           payload.Body,
				"author":         map[string]any{"databaseId": 42, "__typename": "Bot"},
			})
			response = map[string]int{"id": id}
		case "POST /graphql":
			response = map[string]any{"data": map[string]any{
				"repository": map[string]any{"issue": map[string]any{"comments": map[string]any{"nodes": comments}}},
			}}
		default:
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	defer api.Close()
	client, err := github.NewClient(api.URL, "o/r", "1", appPrivateKey(t))
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := agent.CommittedConfig()
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	service, pacing, leases, err := newDecisionServices(store, Config{githubClient: client, agents: profiles},
		github.NewCache(client, nil, store.RecordTarget), log)
	if err != nil || service == nil {
		t.Fatalf("Decision service = %v, %v", service, err)
	}

	q := decisions.Question{
		Target:   7,
		Rule:     "classify",
		Kind:     "classification",
		Cause:    "head",
		Urgent:   true,
		Text:     "Should work continue?",
		Options:  []string{"stop", "continue"},
		Default:  "stop",
		Deadline: time.Hour,
	}
	profile, ok := pacing.Choose(roles.DecisionRole, 0, nil, "")
	if !ok {
		t.Fatal("no profile for Decision")
	}
	var grant controlplane.LeaseGrant
	for range 12 {
		if _, _, err := service.Settle(ctx, q); err != nil {
			t.Fatal(err)
		}
		answer, err := leases.Sync(ctx, "worker", controlplane.SyncReport{
			Labels:    []string{profile.Harness, "system/x86_64-linux"},
			FreeSlots: map[string]int{"agent": 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(answer.Granted) == 1 {
			grant = answer.Granted[0]
			break
		}
		if len(answer.Granted) > 1 {
			t.Fatalf("multiple grants for one Decision: %+v", answer.Granted)
		}
	}
	if grant.ID == "" || grant.Role != roles.DecisionRole || grant.Profile != profile.String() {
		t.Fatalf("unexpected Decision grant: %+v", grant)
	}
	const reason = "The required checks passed."
	if err := leases.RecordResult(ctx, "worker", grant.ID, grant.Generation, controlplane.AttemptResult{
		Outcome: measures.OutcomeDone,
		Body:    []byte(`{"answers":[{"item":"1","answer":"continue","reason":"` + reason + `"}]}`),
	}); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		outcome, _, err := service.Settle(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if outcome.State == decisions.Answered {
			break
		}
	}
	decision, err := decisions.GetDecision(ctx, store, "7/classify/head")
	if err != nil || decision.Phase != "answered" || decision.Answer != "continue" || decision.Reason != reason {
		t.Fatalf("stored Decision = %+v, %v", decision, err)
	}
	attempts, err := store.Attempts(ctx)
	if err != nil || len(attempts) != 1 || attempts[0].ID != grant.ID {
		t.Fatalf("attempts = %+v, %v, want only %s", attempts, err, grant.ID)
	}
	config, _, _ := store.Target()
	wantCeiling := config.Work.RescopeAt.Ordinary
	changed := config.Work.RescopeAt
	changed.Ordinary++
	spend, err := store.AssessIssueSpend(ctx, map[int]controlplane.SpendTerms{7: {Ceiling: changed}})
	if fact := spend[7].Ceiling; err != nil || fact == nil || fact.FirstGrant != grant.ID || fact.InitialAmount != wantCeiling {
		t.Fatalf("ceiling for the Decision's charged issue = %+v, %v, want $%g at grant %s", fact, err, wantCeiling, grant.ID)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(comments) != 2 || !strings.Contains(comments[1]["body"].(string), reason) {
		t.Fatalf("GitHub comments = %+v, want the question and answer with its reason", comments)
	}
}
