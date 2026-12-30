package api

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
)

// Reject a socket other users can reach, and one that a stale file left by an
// earlier run keeps from being served.
func TestServeAnswersOnAPrivateSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "api") // a socket path has a short limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("XDG_RUNTIME_DIR", dir)
	path := status.SocketPath(dir)
	b := Backend{Snapshot: func() status.Status { return status.Status{Repo: "o/r"} }, Log: slog.New(slog.DiscardHandler)}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o666); err != nil {
		t.Fatal(err)
	}

	srv, err := Serve(dir, b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Type() != os.ModeSocket || info.Mode().Perm() != 0o600 {
		t.Errorf("socket mode = %v, want a socket with 0600", info.Mode())
	}
	client := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}}}
	resp, err := client.Get("http://kindling/status")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := status.Decode(resp.Body)
	if err != nil || got.Repo != "o/r" {
		t.Errorf("status = %+v, %v", got, err)
	}
}

// Reject reporting a refused reload as done, or losing why it was refused.
func TestCommandResponses(t *testing.T) {
	var resyncs int
	var refusal error
	h := Handler(Backend{
		Resync: func(context.Context) { resyncs++ },
		Reload: func(context.Context) error { return refusal },
	})
	post := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		return w
	}

	if w := post("/resync"); w.Code != http.StatusAccepted || resyncs != 1 {
		t.Errorf("resync = %d with %d resyncs, want 202 and one", w.Code, resyncs)
	}
	if w := post("/reload"); w.Code != http.StatusNoContent {
		t.Errorf("reload = %d, want 204", w.Code)
	}
	refusal = errors.New("repo changes only with a restart")
	if w := post("/reload"); w.Code != http.StatusUnprocessableEntity || w.Body.String() != refusal.Error()+"\n" {
		t.Errorf("refused reload = %d %q", w.Code, w.Body)
	}
}
