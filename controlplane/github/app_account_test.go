package github

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// Reject holding a caller past its deadline while another App account lookup
// is waiting on GitHub.
func TestAppAccountLookupWaitRespectsContext(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app":
			close(started)
			select {
			case <-release:
				reply(t, w, map[string]string{"slug": "test-app"})
			case <-r.Context().Done():
			}
		case "/users/test-app[bot]":
			reply(t, w, map[string]int{"id": 42})
		default:
			t.Errorf("unexpected lookup request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
	first := make(chan error, 1)
	go func() {
		_, err := api.AppAccountID(t.Context())
		first <- err
	}()
	select {
	case <-started:
	case err := <-first:
		close(release)
		t.Fatalf("initial lookup failed before reaching GitHub: %v", err)
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("initial lookup did not reach GitHub")
	}
	defer func() {
		close(release)
		if err := <-first; err != nil {
			t.Errorf("initial lookup failed: %v", err)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() {
		_, err := api.AppAccountID(ctx)
		second <- err
	}()
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiting caller returned %v, want deadline exceeded", err)
		}
	case <-time.After(time.Second):
		t.Error("waiting caller did not return when its context was canceled")
	}
}
