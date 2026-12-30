// Package api owns kindling's HTTP API: the Unix socket, who may reach it, and
// the routes with their responses. It does not own what a response reports or
// what a request starts, which its Backend supplies, or the wire form, which is
// package status.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Backend is what the API reports and starts.
type Backend struct {
	Repo     string // owner/name
	Snapshot func() status.Status
	// CriticalPath answers for issue n. ready is false until there is a
	// complete issue graph, and listed is false when the graph lacks n.
	CriticalPath func(n int) (result status.CriticalPath, listed, ready bool)
	// Issue reads an issue the graph lacks, to say why.
	Issue func(ctx context.Context, n int) (github.Issue, error)
	// Resync starts a resync and Reload reloads the configuration. Neither
	// waits for the resync that follows.
	Resync func(ctx context.Context)
	Reload func(ctx context.Context) error
	Log    *slog.Logger
}

// Serve answers the API on a Unix socket under stateDir that only kindling's
// user can reach. The caller holds the state directory's lock and closes the
// server.
func Serve(stateDir string, b Backend) (*http.Server, error) {
	path := status.SocketPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// The caller's lock proves no other kindling owns this socket.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: Handler(b), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
			b.Log.Error("api", "err", err)
		}
	}()
	return srv, nil
}

// Handler routes the API's requests to b.
func Handler(b Backend) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", b.serveStatus)
	mux.HandleFunc("GET /critical-path/{issue}", b.serveCriticalPath)
	mux.HandleFunc("POST /resync", func(w http.ResponseWriter, r *http.Request) {
		b.Resync(r.Context())
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("POST /reload", func(w http.ResponseWriter, r *http.Request) {
		if err := b.Reload(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func (b Backend) serveStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = status.Encode(w, b.Snapshot())
}

func (b Backend) serveCriticalPath(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("issue"))
	if err != nil || n <= 0 {
		http.Error(w, "issue number must be a positive integer", http.StatusBadRequest)
		return
	}
	result, listed, ready := b.CriticalPath(n)
	if !ready {
		http.Error(w, "no complete issue graph yet", http.StatusServiceUnavailable)
		return
	}
	if listed {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
		return
	}

	i, err := b.Issue(r.Context(), n)
	switch {
	case github.IsNotFound(err):
		http.Error(w, fmt.Sprintf("#%d does not exist in %s", n, b.Repo), http.StatusNotFound)
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadGateway)
	case i.PullRequest != nil:
		http.Error(w, fmt.Sprintf("#%d is a pull request", n), http.StatusConflict)
	case i.State != "open":
		http.Error(w, fmt.Sprintf("#%d is closed", n), http.StatusConflict)
	default:
		http.Error(w, fmt.Sprintf("#%d is newer than the last poll. Run kindling resync", n), http.StatusConflict)
	}
}
