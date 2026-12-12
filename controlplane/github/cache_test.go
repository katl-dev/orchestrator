package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/target"
)

// Looking up a completed item must not fetch it on a cache miss. An
// invalidation may refresh it once, and a repository scan can surface a reopen.
func TestKnownIssueUsesInvalidationAndResync(t *testing.T) {
	api := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		switch {
		case strings.HasPrefix(req.Query, "query Issue("):
			repositoryReply(t, w, "issue", graphIssue{Number: 7, State: "CLOSED"})
		case strings.HasPrefix(req.Query, "query Issues("):
			repositoryReply(t, w, "issues", map[string]any{"nodes": []graphIssue{{Number: 7, State: "OPEN"}}})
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

func fakeTargetResync(t *testing.T, targetResponse func(http.ResponseWriter)) *fakeAPI {
	t.Helper()
	return fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		switch {
		case strings.HasPrefix(req.Query, "query Issues("):
			repositoryReply(t, w, "issues", map[string]any{"nodes": []graphIssue{{Number: 7, State: "OPEN"}}})
		case strings.HasPrefix(req.Query, "query PRs("):
			repositoryReply(t, w, "pullRequests", map[string]any{})
		case strings.HasPrefix(req.Query, "query TargetConfig("):
			if req.Variables.Path != target.ConfigPath {
				t.Errorf("target path = %q, want %q", req.Variables.Path, target.ConfigPath)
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
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
priorities = ["p0"]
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
				"text": tc.text, "isBinary": tc.binary, "isTruncated": tc.truncated,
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
