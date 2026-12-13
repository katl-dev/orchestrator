package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Rejects following the signed URL with the App transport or keeping the
// beginning of a long log. The endpoints reject check writes.
func TestJobLogFollowsRedirectWithoutAppToken(t *testing.T) {
	const keep = 75
	log := strings.Repeat("log history\n", 4000) + "the last line\n"
	tail := log[len(log)-keep:]
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
			t.Error("log host received a non-GET request or an Authorization header")
		}
		if r.URL.Query().Get("signature") != "signed" {
			t.Error("log host did not receive the signed URL")
		}
		if r.Header.Get("Range") != "bytes=-75" {
			t.Error("request did not ask for the log suffix")
		}
		if r.URL.Query().Get("partial") == "1" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", len(log)-keep, len(log)-1, len(log)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, tail)
			return
		}
		_, _ = io.WriteString(w, log)
	}))
	defer download.Close()

	fake := fakeGitHub(t, false, nil)
	fake.rest = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer token-1" {
			t.Errorf("unexpected log API request %s %s", r.Method, r.URL.Path)
		}
		location := download.URL + "/file?signature=signed"
		switch r.URL.Path {
		case "/repos/o/r/actions/jobs/405/logs":
		case "/repos/o/r/actions/jobs/406/logs":
			location += "&partial=1"
		default:
			t.Errorf("unexpected job log endpoint %s", r.URL.Path)
		}
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusFound)
	}
	for _, job := range []int64{405, 406} {
		got, err := fake.JobLog(t.Context(), job, keep)
		if err != nil || string(got) != tail {
			t.Fatalf("job %d tail = %q, %v", job, got, err)
		}
	}
}

// Rejects treating a response cut short of its declared length as a complete
// log, including when the bytes received exactly fill the tail buffer.
func TestJobLogRejectsTruncatedBody(t *testing.T) {
	const partial = "incomplete log"
	download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(partial)+1))
		_, _ = io.WriteString(w, partial)
	}))
	defer download.Close()

	fake := fakeGitHub(t, false, nil)
	fake.rest = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", download.URL)
		w.WriteHeader(http.StatusFound)
	}
	for _, keep := range []int{len(partial), len(partial) + 1} {
		got, err := fake.JobLog(t.Context(), 405, keep)
		if !errors.Is(err, io.ErrUnexpectedEOF) || len(got) != 0 {
			t.Fatalf("keeping %d bytes returned %q, %v", keep, got, err)
		}
	}
}

// Rejects losing the deadline cause before headers or during the body read,
// or exposing the signed URL in an error.
func TestJobLogPreservesDownloadDeadline(t *testing.T) {
	fake := fakeGitHub(t, false, nil)
	fake.rest = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://log.test/file?signature=secret")
		w.WriteHeader(http.StatusFound)
	}
	for _, duringBody := range []bool{false, true} {
		fake.auth.raw.Transport = timedOutLogTransport{duringBody: duringBody}
		_, err := fake.JobLog(t.Context(), 405, 75)
		if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "signature") {
			t.Fatalf("signed download deadline (during body = %t) = %v", duringBody, err)
		}
	}
}

type timedOutLogTransport struct{ duringBody bool }

func (transport timedOutLogTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "log.test" {
		return http.DefaultTransport.RoundTrip(r)
	}
	if transport.duringBody {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(timedOutLogBody{})}, nil
	}
	return nil, context.DeadlineExceeded
}

type timedOutLogBody struct{}

func (timedOutLogBody) Read([]byte) (int, error) { return 0, context.DeadlineExceeded }

// Rejects listing only the latest filtered runs or losing App, suite and
// output metadata while mapping GitHub's response.
func TestMergeCheckRunsRetainsCIEvidence(t *testing.T) {
	fake := fakeGitHub(t, false, nil)
	fake.rest = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/commits/head/check-runs" || r.URL.Query().Get("filter") != "all" {
			t.Errorf("unexpected check request %s %s", r.Method, r.URL)
		}
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", "<"+fake.baseURL+r.URL.RequestURI()+"&page=2>; rel=\"next\"")
			_, _ = io.WriteString(w, `{"check_runs":[{"id":2,"name":"CI","status":"queued","conclusion":null,"html_url":"https://example.test/runs/2","app":{"slug":"github-actions"},"check_suite":{"id":5},"output":{"title":"Waiting"}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"check_runs":[{"id":1,"name":"Build","status":"completed","conclusion":"failure","app":{"slug":"github-actions"},"check_suite":{"id":5},"output":{"title":"Build failed"}}]}`)
	}
	runs, err := fake.MergeCheckRuns(t.Context(), "head")
	want := MergeCheckRun{ID: 2, Name: "CI", Status: "queued", URL: "https://example.test/runs/2", AppSlug: "github-actions", SuiteID: 5, Title: "Waiting"}
	if err != nil || len(runs) != 2 || runs[0] != want || runs[1].ID != 1 || runs[1].SuiteID != 5 || runs[1].Conclusion != "failure" {
		t.Fatalf("checks = %+v, %v", runs, err)
	}
}

// Rejects taking a warning or the last failure, or ignoring later pages.
func TestFirstFailureAnnotationFollowsPages(t *testing.T) {
	fake := fakeGitHub(t, false, nil)
	fake.rest = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/check-runs/405/annotations" {
			t.Errorf("unexpected annotations request %s %s", r.Method, r.URL.Path)
		}
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Set("Link", "<"+fake.baseURL+r.URL.RequestURI()+"&page=2>; rel=\"next\"")
			_, _ = io.WriteString(w, `[{"annotation_level":"warning","path":"wrong.go","start_line":1,"message":"warning"}]`)
		case "2":
			w.Header().Set("Link", "<"+fake.baseURL+r.URL.Path+"?page=3>; rel=\"next\"")
			_, _ = io.WriteString(w, `[{"annotation_level":"failure","path":"src.go","start_line":5,"message":"broken"},{"annotation_level":"failure","path":"later.go","start_line":6,"message":"later"}]`)
		default:
			t.Error("annotations read beyond the first failure")
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}
	first, err := fake.FirstFailureAnnotation(t.Context(), 405)
	if err != nil || first == nil || *first != (CheckAnnotation{Path: "src.go", Line: 5, Message: "broken"}) {
		t.Fatalf("first failure = %+v, %v", first, err)
	}
}
