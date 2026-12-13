package issuegraph

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/katl-dev/orchestrator/issues"
)

const emptyRepository = `{"data":{"repository":{"nameWithOwner":"Katl-Dev/Katl","issues":{"nodes":[]}}}}`

type graphTransport func(*http.Request) (*http.Response, error)

func (f graphTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func graphResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Request: req, Body: io.NopCloser(strings.NewReader(body)),
	}
}

// A transient failure can recover, a persistent one exhausts the attempt
// limit, and rate limits are reported on the first response.
func TestReadRetry(t *testing.T) {
	t.Setenv("GH_TOKEN", "test-token")
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	for _, tc := range []struct {
		name     string
		status   int
		recover  bool
		attempts int
	}{
		{name: "transient HTTP failure", status: http.StatusBadGateway, recover: true, attempts: 2},
		{name: "persistent HTTP failure", status: http.StatusBadGateway, attempts: 4},
		{name: "transport failure", recover: true, attempts: 2},
		{name: "rate limit", status: http.StatusTooManyRequests, attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				at := time.Now()
				calls := 0
				transport := graphTransport(func(req *http.Request) (*http.Response, error) {
					defer func() { _ = req.Body.Close() }()
					calls++
					if calls > tc.attempts {
						t.Fatalf("retried after %d calls", tc.attempts)
					}
					if tc.recover && calls == 2 {
						return graphResponse(req, http.StatusOK, emptyRepository), nil
					}
					if tc.status == 0 {
						return nil, errors.New("connection reset")
					}
					return graphResponse(req, tc.status, ""), nil
				})
				snapshot, err := Read(t.Context(), "katl-dev/katl", at, issues.Labels{}, transport)
				if calls != tc.attempts {
					t.Errorf("sent %d requests, want %d", calls, tc.attempts)
				}
				if tc.recover {
					if err != nil || snapshot.Repository != "Katl-Dev/Katl" || !snapshot.At.Equal(at) {
						t.Errorf("Read = %+v, %v, want a snapshot at %s", snapshot, err, at)
					}
				} else if err == nil || !reflect.DeepEqual(snapshot, issues.GraphSnapshot{}) {
					t.Errorf("Read = %+v, %v, want an error with no snapshot", snapshot, err)
				}
			})
		})
	}
}

// Cancel while waiting to retry, before the next request is sent.
func TestReadStopsRetryingOnCancellation(t *testing.T) {
	t.Setenv("GH_TOKEN", "test-token")
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		calls := 0
		transport := graphTransport(func(req *http.Request) (*http.Response, error) {
			defer func() { _ = req.Body.Close() }()
			calls++
			return graphResponse(req, http.StatusBadGateway, ""), nil
		})
		_, err := Read(ctx, "katl-dev/katl", time.Now(), issues.Labels{}, transport)
		if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
			t.Errorf("Read returned %v after %d calls, want deadline exceeded after one call", err, calls)
		}
	})
}

// A malformed page or failed query discards the facts already collected.
// Missing references are tolerated only when every GraphQL error is NOT_FOUND
// and the errors came from the reference query.
func TestReadRejectsIncompleteSnapshots(t *testing.T) {
	t.Setenv("GH_TOKEN", "test-token")
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	const repositoryNotFound = `{"data":{"repository":null},"errors":[{"type":"NOT_FOUND","message":"repository missing"}]}`
	const referenceErrors = `{"data":{"repository":{"n2":null,"n3":null}},"errors":[
		{"type":"NOT_FOUND","message":"reference missing"},
		{"type":"FORBIDDEN","message":"reference denied"}]}`
	const design = `{"data":{"repository":{"nameWithOwner":"katl-dev/katl","issues":{"nodes":[
		{"number":1,"state":"OPEN","body":"Closes when: #2 and #3","labels":{"nodes":[{"name":"design"}]}}
	]}}}}`
	const repeatedCursor = `{"data":{"repository":{"nameWithOwner":"katl-dev/katl","issues":{"pageInfo":{"hasNextPage":true,"endCursor":"next"}}}}}`
	const emptyCursor = `{"data":{"repository":{"nameWithOwner":"katl-dev/katl","issues":{"pageInfo":{"hasNextPage":true}}}}}`
	for _, tc := range []struct {
		name    string
		replies []string
		want    string
	}{
		{name: "repository not found", replies: []string{repositoryNotFound}, want: "repository missing"},
		{name: "reference query denied", replies: []string{design, referenceErrors}, want: "reference denied"},
		{name: "repeated cursor", replies: []string{repeatedCursor, repeatedCursor}, want: "cursor did not advance"},
		{name: "empty cursor", replies: []string{emptyCursor}, want: "cursor did not advance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			transport := graphTransport(func(req *http.Request) (*http.Response, error) {
				defer func() { _ = req.Body.Close() }()
				if calls >= len(tc.replies) {
					t.Fatalf("unexpected request after %d calls", calls)
				}
				body := tc.replies[calls]
				calls++
				return graphResponse(req, http.StatusOK, body), nil
			})
			snapshot, err := Read(t.Context(), "katl-dev/katl", time.Now(), issues.Labels{Design: []string{"design"}}, transport)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !reflect.DeepEqual(snapshot, issues.GraphSnapshot{}) {
				t.Errorf("Read = %+v, %v, want no snapshot and an error containing %q", snapshot, err, tc.want)
			}
		})
	}
}
