package github

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A close interleaved between the status read and mutation could reopen
// a closed issue. GitHub uses an open status to reopen closed issues.
func TestIssueStatusSerializesWithClose(t *testing.T) {
	read, release := make(chan struct{}), make(chan struct{})
	closed := make(chan struct{})
	var open atomic.Bool
	open.Store(true)
	c := newTestClient(t, func(r *http.Request) *http.Response {
		if r.Method == http.MethodPatch {
			open.Store(false)
			close(closed)
			return jsonResponse(200, `{}`, nil)
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "setIssueStatus") {
			open.Store(true)
			return jsonResponse(200, `{"data":{"setIssueStatus":{"clientMutationId":null}}}`, nil)
		}
		close(read)
		<-release
		return jsonResponse(200, `{"data":{"repository":{"issue":{"id":"issue","state":"OPEN","status":{"id":"todo"}}}}}`, nil)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	displayDone, closeDone := make(chan error, 1), make(chan error, 1)
	go func() { displayDone <- c.SetIssueStatus(ctx, 7, "started") }()
	select {
	case <-read:
	case <-ctx.Done():
		close(release)
		t.Fatal("status read did not start")
	}
	closeStarted := make(chan struct{})
	go func() {
		close(closeStarted)
		closeDone <- c.CloseObsoleteIssue(ctx, 7)
	}()
	<-closeStarted
	select {
	case <-closed:
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-displayDone; err != nil {
		t.Fatal(err)
	}
	if err := <-closeDone; err != nil {
		t.Fatal(err)
	}
	if open.Load() {
		t.Fatal("status mutation reopened the obsolete issue")
	}
}
