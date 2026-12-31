package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/target"
)

// An in-memory GitHub transport lets the fake clock advance while resync waits.
type fakeGitHubTransport http.HandlerFunc

func (h fakeGitHubTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer func() { _ = req.Body.Close() }()
	}
	w := httptest.NewRecorder()
	h(w, req)
	return w.Result(), nil
}

// Reject a cache that waits five minutes for changes without a delivery, or
// a settings loop that picks up the cache's faster cadence.
func TestResyncAndSettingsCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex // Guards the fake GitHub issue and read counters.
		issue := graphIssue{Number: 7, State: "OPEN", Title: "Original", UpdatedAt: time.Now(), IssueFieldValues: &connection[graphIssueFieldValue]{}}
		var fullPasses, settingsReads int
		transport := fakeGitHubTransport(func(w http.ResponseWriter, req *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch req.URL.Path {
			case "/graphql":
				var query fakeQuery
				if err := json.NewDecoder(req.Body).Decode(&query); err != nil {
					t.Errorf("decode GraphQL request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch {
				case strings.HasPrefix(query.Query, "query Issues("):
					if len(query.Variables.States) == 1 && query.Variables.States[0] == "OPEN" {
						fullPasses++
					}
					repositoryReply(t, w, "issues", map[string]any{"nodes": []graphIssue{issue}})
				case strings.HasPrefix(query.Query, "query PRs("):
					repositoryReply(t, w, "pullRequests", map[string]any{})
				case strings.HasPrefix(query.Query, "query TargetConfig("):
					repositoryReply(t, w, "issueFields", nil)
				default:
					t.Errorf("unexpected GraphQL query: %s", query.Query)
					w.WriteHeader(http.StatusBadRequest)
				}
			case "/repos/o/r/rulesets":
				reply(t, w, []int{})
			case "/repos/o/r/immutable-releases":
				settingsReads++
				reply(t, w, map[string]bool{"enabled": true})
			default:
				t.Errorf("unexpected GitHub path: %s", req.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		})
		client := &Client{
			baseURL: "https://github.test",
			owner:   "o",
			repo:    "r",
			http:    &http.Client{Transport: transport},
			auth:    &appTransport{repositoryPath: "o/r"},
		}
		cache := NewCache(client, nil, nil)
		settings := NewSettings(client, &RunnerTokens{appID: 73})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go cache.Run(ctx, slog.New(slog.DiscardHandler))
		go settings.Run(ctx, slog.New(slog.DiscardHandler))
		synctest.Wait()
		check := func(title string, full, settings int) {
			t.Helper()
			cached, err := cache.KnownIssue(ctx, 7)
			if err != nil || cached.Title != title {
				t.Errorf("cached issue title = %q, want %q, error = %v", cached.Title, title, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if fullPasses != full || settingsReads != settings {
				t.Errorf("full passes = %d, settings reads = %d, want %d and %d", fullPasses, settingsReads, full, settings)
			}
		}
		check("Original", 1, 1)
		synctest.Sleep(time.Second)
		mu.Lock()
		issue.Title, issue.UpdatedAt = "Changed", time.Now()
		mu.Unlock()
		synctest.Sleep(59*time.Second - time.Nanosecond)
		check("Original", 1, 1)
		synctest.Sleep(time.Nanosecond)
		check("Changed", 1, 1)
		synctest.Sleep(4*time.Minute - time.Nanosecond)
		check("Changed", 1, 1)
		synctest.Sleep(time.Nanosecond)
		check("Changed", 1, 2)
		synctest.Sleep(55*time.Minute - time.Nanosecond)
		check("Changed", 1, 12)
		synctest.Sleep(time.Nanosecond)
		check("Changed", 2, 13)
	})
}

// Looking up a completed item must not fetch it on a cache miss. An
// invalidation may refresh it once, and a repository scan can surface a reopen.
func TestKnownIssueUsesInvalidationAndResync(t *testing.T) {
	api := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		switch {
		case strings.HasPrefix(req.Query, "query Issue("):
			repositoryReply(t, w, "issue", graphIssue{Number: 7, State: "CLOSED", IssueFieldValues: &connection[graphIssueFieldValue]{}})
		case strings.HasPrefix(req.Query, "query Issues("):
			repositoryReply(t, w, "issues", map[string]any{"nodes": []graphIssue{{Number: 7, State: "OPEN", IssueFieldValues: &connection[graphIssueFieldValue]{}}}})
		case strings.HasPrefix(req.Query, "query PRs("):
			repositoryReply(t, w, "pullRequests", map[string]any{})
		default:
			t.Errorf("unexpected query: %s", req.Query)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	cache := NewCache(api.Client, nil, nil)
	ctx := t.Context()
	if _, err := cache.KnownIssue(ctx, 7); !errors.Is(err, ErrNotFound) || api.calls != 0 {
		t.Fatalf("cold lookup made %d requests, error %v", api.calls, err)
	}
	cache.InvalidateIssue(7)
	for range 2 {
		if issue, err := cache.KnownIssue(ctx, 7); err != nil || issue.State != "CLOSED" || api.calls != 1 {
			t.Fatalf("closed lookup returned %q after %d requests, error %v", issue.State, api.calls, err)
		}
	}
	if err := cache.resync(ctx, true); err != nil {
		t.Fatal(err)
	}
	if issue, err := cache.KnownIssue(ctx, 7); err != nil || issue.State != "OPEN" || api.calls != 3 {
		t.Fatalf("reopened lookup returned %q after %d requests, error %v", issue.State, api.calls, err)
	}
}

// A full scan must neither evict a merged snapshot nor keep an absent OPEN one.
func TestFullResyncRetainsMergedPR(t *testing.T) {
	now := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	prs := []graphPR{
		{Number: 5, State: "MERGED", Merged: true, UpdatedAt: now},
		{Number: 6, State: "OPEN", UpdatedAt: now.Add(-time.Minute)},
	}
	cache, individualReads := fakePRResync(t, &prs)
	ctx := t.Context()
	if err := cache.resync(ctx, false); err != nil {
		t.Fatal(err)
	}
	prs[1].State, prs[1].UpdatedAt = "CLOSED", now.Add(time.Minute)
	if err := cache.resync(ctx, true); err != nil {
		t.Fatal(err)
	}
	if pr, err := cache.PR(ctx, 5); err != nil || !pr.Merged || *individualReads != 0 {
		t.Fatalf("merged PR = %+v after %d individual reads, want a cached merge, error = %v", pr, *individualReads, err)
	}
	if pr, err := cache.PR(ctx, 6); err != nil || pr.State != "CLOSED" || *individualReads != 1 {
		t.Fatalf("closed PR = %+v after %d individual reads, want one read for closure, error = %v", pr, *individualReads, err)
	}
}

// A full scan must not advance the watermark past a merged PR's unseen label.
func TestFullResyncLeavesMergedPRUpdateForIncrementalPass(t *testing.T) {
	now := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	prs := []graphPR{{Number: 5, State: "MERGED", Merged: true, UpdatedAt: now}}
	cache, individualReads := fakePRResync(t, &prs)
	ctx := t.Context()
	if err := cache.resync(ctx, false); err != nil {
		t.Fatal(err)
	}
	prs = []graphPR{
		{Number: 6, State: "OPEN", UpdatedAt: now.Add(2 * time.Minute)},
		{
			Number:    5,
			State:     "MERGED",
			Merged:    true,
			UpdatedAt: now.Add(time.Minute),
			Labels:    connection[graphLabel]{Nodes: []graphLabel{{Name: "user-facing"}}},
		},
	}
	if err := cache.resync(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := cache.resync(ctx, false); err != nil {
		t.Fatal(err)
	}
	if pr, err := cache.PR(ctx, 5); err != nil || !slices.Equal(pr.Labels, []string{"user-facing"}) || *individualReads != 0 {
		t.Fatalf("merged PR labels = %v after %d individual reads, want a cached user-facing label, error = %v", pr.Labels, *individualReads, err)
	}
}

func fakePRResync(t *testing.T, prs *[]graphPR) (*Cache, *int) {
	t.Helper()
	var individualReads int
	transport := fakeGitHubTransport(func(w http.ResponseWriter, req *http.Request) {
		var query fakeQuery
		if err := json.NewDecoder(req.Body).Decode(&query); err != nil {
			t.Fatalf("decode GraphQL request: %v", err)
		}
		switch {
		case strings.HasPrefix(query.Query, "query Issues("):
			repositoryReply(t, w, "issues", map[string]any{})
		case strings.HasPrefix(query.Query, "query PRs("):
			var nodes []graphPR
			for _, pr := range *prs {
				if slices.Contains(query.Variables.States, pr.State) {
					nodes = append(nodes, pr)
				}
			}
			repositoryReply(t, w, "pullRequests", map[string]any{"nodes": nodes})
		case strings.HasPrefix(query.Query, "query PR("):
			individualReads++
			for _, pr := range *prs {
				if pr.Number == query.Variables.Number {
					repositoryReply(t, w, "pullRequest", pr)
					return
				}
			}
			repositoryReply(t, w, "pullRequest", nil)
		default:
			t.Fatalf("unexpected GraphQL query: %s", query.Query)
		}
	})
	client := &Client{baseURL: "https://github.test", owner: "o", repo: "r", http: &http.Client{Transport: transport}}
	return NewCache(client, nil, nil), &individualReads
}

func fakeTargetResync(t *testing.T, targetResponse func(http.ResponseWriter)) *fakeAPI {
	t.Helper()
	return fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		switch {
		case strings.HasPrefix(req.Query, "query Issues("):
			repositoryReply(t, w, "issues", map[string]any{"nodes": []graphIssue{{Number: 7, State: "OPEN", IssueFieldValues: &connection[graphIssueFieldValue]{}}}})
		case strings.HasPrefix(req.Query, "query PRs("):
			repositoryReply(t, w, "pullRequests", map[string]any{})
		case strings.HasPrefix(req.Query, "query TargetConfig("):
			if req.Variables.Path != target.ConfigPath {
				t.Errorf("target path = %q, want %q", req.Variables.Path, target.ConfigPath)
			}
			if !strings.Contains(req.Query, "issueFields(first: 25)") {
				t.Error("target query omits the issue fields page")
			}
			targetResponse(w)
		default:
			t.Errorf("unexpected query: %s", req.Query)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
}

// Each observation must pair the file with its own commit. Rejections must
// retain the last valid pair, including when the text is only a truncated prefix.
func TestResyncRecordsTargetConfiguration(t *testing.T) {
	const config = `[commands]
check = ["check"]
timeout = "1m"
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
[scope]
milestone = %q
`
	path := filepath.Join(t.TempDir(), "store.db")
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	branches := make(chan map[string]any, 1)
	fake := fakeTargetResync(t, func(w http.ResponseWriter) {
		select {
		case branch := <-branches:
			repositoryReply(t, w, "defaultBranchRef", branch)
		default:
			t.Error("unexpected extra target read")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	var recordedCommit string
	var recordErr error
	var finishPass context.CancelFunc
	cache := NewCache(fake.Client, nil, func(data []byte, commit string) error {
		recordedCommit = commit
		recordErr = store.RecordTarget(data, commit)
		finishPass()
		return recordErr
	})
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	for _, tc := range []struct {
		commit, text, wantCommit, wantMilestone string
		binary, truncated                       bool
	}{
		{commit: "c0"},
		{commit: "c1", text: fmt.Sprintf(config, "first"), wantCommit: "c1", wantMilestone: "first"},
		{commit: "c2", text: fmt.Sprintf(config, "next"), wantCommit: "c2", wantMilestone: "next"},
		{commit: "c3", text: "[commands]", wantCommit: "c2", wantMilestone: "next"},
		{commit: "c4", text: fmt.Sprintf(config, "binary"), binary: true, wantCommit: "c2", wantMilestone: "next"},
		{commit: "c5", text: fmt.Sprintf(config, "prefix"), truncated: true, wantCommit: "c2", wantMilestone: "next"},
	} {
		var file any
		if tc.text != "" {
			file = map[string]any{"object": map[string]any{
				"text":        tc.text,
				"isBinary":    tc.binary,
				"isTruncated": tc.truncated,
			}}
		}
		branches <- map[string]any{"target": map[string]any{"oid": tc.commit, "file": file}}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		finishPass = cancel
		cache.Run(ctx, log)
		cancel()
		if rejected := tc.commit != tc.wantCommit; recordedCommit != tc.commit || (recordErr != nil) != rejected {
			t.Fatalf("recorder saw commit %q with error %v, want %q with rejection=%v", recordedCommit, recordErr, tc.commit, rejected)
		}
		cfg, commit, ok := store.Target()
		if commit != tc.wantCommit || ok != (tc.wantCommit != "") || cfg.Scope.Milestone != tc.wantMilestone {
			t.Fatalf("after %s, Target = (%q, %t, milestone %q), want commit %q, milestone %q", tc.commit, commit, ok, cfg.Scope.Milestone, tc.wantCommit, tc.wantMilestone)
		}
	}
}

// A failed target query must leave the successful issue scan available.
func TestTargetReadFailureKeepsIssues(t *testing.T) {
	fake := fakeTargetResync(t, func(w http.ResponseWriter) {
		reply(t, w, map[string]any{"errors": []any{map[string]string{"message": "target read failed"}}})
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	log := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.MessageKey && a.Value.String() == "read target configuration" {
				cancel()
			}
			return a
		},
	}))
	cache := NewCache(fake.Client, nil, func(_ []byte, commit string) error {
		t.Errorf("recorded commit %q after a failed target read", commit)
		return nil
	})
	cache.Run(ctx, log)
	if ctx.Err() != context.Canceled {
		t.Fatalf("resync ended with %v, want target read warning", ctx.Err())
	}
	if issues := cache.OpenIssues(); len(issues) != 1 || issues[0].Number != 7 {
		t.Fatalf("open issues = %+v, want #7", issues)
	}
}

// Reject notifying Scope only when a changed issue is returned, or publishing
// an incomplete graph after a page fails.
func TestResyncNotifiesCompleteRepositoryEvenWhenUnchanged(t *testing.T) {
	stamp := time.Now()
	fail := false
	api := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		switch {
		case strings.HasPrefix(req.Query, "query Issues("):
			if req.Variables.After != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			n := 7
			if fail {
				n = 8
			}
			repositoryReply(t, w, "issues", map[string]any{
				"nodes":    []graphIssue{{Number: n, State: "OPEN", UpdatedAt: stamp, IssueFieldValues: &connection[graphIssueFieldValue]{}}},
				"pageInfo": map[string]any{"hasNextPage": fail, "endCursor": "another-page"},
			})
		case strings.HasPrefix(req.Query, "query PRs("):
			repositoryReply(t, w, "pullRequests", map[string]any{})
		default:
			t.Fatalf("unexpected query: %s", req.Query)
		}
	})
	prepared, notifications := 0, 0
	cache := NewCache(api.Client, func(n int) {
		if prepared != notifications+1 {
			t.Errorf("issue #%d requeued before resync preparation", n)
		}
	}, nil)
	cache.OnResync(func() { prepared++ }, func() {
		notifications++
		open := cache.OpenIssues()
		if len(open) != 1 || open[0].Number != 7 || !cache.HasResynced() {
			t.Errorf("notification saw incomplete repository: %v", open)
		}
	})
	if err := cache.resync(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if err := cache.resync(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	fail = true
	if err := cache.resync(t.Context(), true); err == nil {
		t.Fatal("a failed page published a resync")
	}
	if prepared != 2 || notifications != 2 || len(cache.OpenIssues()) != 1 || cache.OpenIssues()[0].Number != 7 {
		t.Fatalf("prepared = %d, notifications = %d, open = %v", prepared, notifications, cache.OpenIssues())
	}
}
