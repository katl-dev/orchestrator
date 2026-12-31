package controlplanecmd

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/release"
)

// Reject waking releases without outstanding runs or routing a delivery
// through PR callbacks using fields from its payload.
func TestWorkflowRunWebhookRequeuesRelease(t *testing.T) {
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

	client, err := github.NewClient("http://unused.invalid", "o/r", "42", appPrivateKey(t))
	if err != nil {
		t.Fatal(err)
	}
	var ready readiness
	ready.set(store, nil)
	var measureLoop atomic.Pointer[controlplane.MeasuresLoop]
	callbacks := webhookCallbacks(&ready, &measureLoop, slog.New(slog.NewTextHandler(io.Discard, nil)))
	callbacks.PRChanged = func() { t.Error("workflow delivery reached PRChanged") }
	handler := github.NewWebhook(github.NewCache(client, nil, nil), "secret", callbacks)

	key := controlplane.Key{Kind: controlplane.Release, ID: "1-0"}
	var woke []controlplane.Key
	defer store.Subscribe(func(key controlplane.Key) { woke = append(woke, key) })()
	var revision int64
	for _, tc := range []struct {
		name       string
		dispatches []release.Dispatch
		want       []controlplane.Key
	}{
		{name: "no dispatches"},
		{name: "following", dispatches: []release.Dispatch{{Create: github.KeyedCreate{ObjectID: 22}}}, want: []controlplane.Key{key}},
		{name: "completed", dispatches: []release.Dispatch{{Create: github.KeyedCreate{ObjectID: 22}, Completed: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(release.Record{Key: key.ID, Dispatches: tc.dispatches})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Write(ctx, key, controlplane.Change{
				ExpectedRevision: revision,
				Phase:            string(release.Working),
				Data:             data,
				Cause:            "seed release",
			}); err != nil {
				t.Fatal(err)
			}
			revision++
			woke = nil
			body := `{"repository":{"full_name":"o/r"},"workflow_run":{"id":99,"head_branch":"seter/issue-7"},"pull_request":{"number":4}}`
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, signedWebhookRequest("workflow_run", tc.name, body))
			if response.Code != http.StatusOK || !slices.Equal(woke, tc.want) {
				t.Fatalf("delivery status %d, woke %v, want %v", response.Code, woke, tc.want)
			}
		})
	}
}
