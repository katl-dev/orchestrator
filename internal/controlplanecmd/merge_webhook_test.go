package controlplanecmd

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/katl-dev/orchestrator/controlplane/workitem"
)

// Rejects requeueing only the PR in a merge group's ref, missing the PR head
// branch on pull_request, or waking entries whose outcome is already recorded.
func TestMergeWebhooksRequeueWorkItems(t *testing.T) {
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
	for i, phase := range []string{workitem.MergeQueued, workitem.MergeQueued, workitem.MergeEnqueueing, workitem.MergeRemoved} {
		item := controlplane.IssueKey(i + 7)
		if _, err := store.Write(ctx, controlplane.Key{Kind: controlplane.Merge, ID: item.ID}, controlplane.Change{
			Phase: phase,
			Data:  json.RawMessage(`{}`),
			Cause: "seed merge state",
		}); err != nil {
			t.Fatal(err)
		}
	}
	client, err := github.NewClient("http://unused.invalid", "o/r", "42", appPrivateKey(t))
	if err != nil {
		t.Fatal(err)
	}
	var ready readiness
	ready.set(store, nil)
	var measureLoop atomic.Pointer[controlplane.MeasuresLoop]
	var woke []string
	defer store.Subscribe(func(key controlplane.Key) {
		if key.Kind == controlplane.WorkItem {
			woke = append(woke, key.ID)
		}
	})()
	callbacks := webhookCallbacks(&ready, &measureLoop, slog.New(slog.NewTextHandler(io.Discard, nil)))
	handler := github.NewWebhook(github.NewCache(client, nil, nil), "secret", callbacks)
	deliver := func(event, body string, want ...string) {
		t.Helper()
		woke = nil
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, signedWebhookRequest(event, event, body))
		slices.Sort(woke)
		if response.Code != http.StatusOK || !slices.Equal(woke, want) {
			t.Fatalf("%s status %d, woke %v, want %v", event, response.Code, woke, want)
		}
	}
	deliver("pull_request", `{"repository":{"full_name":"o/r"},"pull_request":{"number":24,"head":{"ref":"seter/issue-7"}}}`, "7")
	deliver("check_run", `{"repository":{"full_name":"o/r"},"check_run":{"check_suite":{"head_branch":"seter/issue-7"},"pull_requests":[]}}`, "7")
	deliver("check_suite", `{"repository":{"full_name":"o/r"},"check_suite":{"head_branch":"seter/issue-8","pull_requests":[]}}`, "8")
	deliver("merge_group", `{"repository":{"full_name":"o/r"},"merge_group":{"head_ref":"refs/heads/gh-readonly-queue/main/pr-24-abc"}}`, "7", "8", "9")
}

func signedWebhookRequest(event, delivery, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewBufferString(body))
	mac := hmac.New(sha256.New, []byte("secret"))
	_, _ = mac.Write([]byte(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	return req
}
