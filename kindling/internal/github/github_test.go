package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConflicts(t *testing.T) {
	no, yes := false, true
	tests := []struct {
		mergeable *bool
		state     string
		want      bool
	}{
		{nil, "unknown", false}, // GitHub has not computed it yet
		{&yes, "clean", false},
		{&yes, "behind", false},
		{&no, "dirty", true},
	}
	for _, tt := range tests {
		p := &PR{Mergeable: tt.mergeable, MergeableState: tt.state}
		if got := p.Conflicts(); got != tt.want {
			t.Errorf("mergeable=%v state=%s: got %v", tt.mergeable, tt.state, got)
		}
	}
}

type roundTrip func(*http.Request) *http.Response

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := f(r)
	resp.Request = r
	return resp, nil
}

func newTestClient(t *testing.T, rt roundTrip) *Client {
	t.Helper()
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	t.Setenv("GH_HOST", "")
	t.Setenv("GH_TOKEN", "test")
	c, err := New("o/r", rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func jsonResponse(status int, body string, header http.Header) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	header.Set("Content-Type", "application/json")
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

// FileAt must preserve path separators, escape each component and decode
// GitHub's wrapped base64.
func TestFileAtReadsEscapedPathAtRef(t *testing.T) {
	c := newTestClient(t, func(r *http.Request) *http.Response {
		const want = "/repos/o/r/contents/dir/a%20b.go?ref=abcdef"
		if r.Method != http.MethodGet || r.URL.RequestURI() != want {
			t.Errorf("request = %s %s, want GET %s", r.Method, r.URL.RequestURI(), want)
		}
		return jsonResponse(200, `{"type":"file","encoding":"base64","content":"aGVs\nbG8K\n"}`, nil)
	})

	got, err := c.FileAt(context.Background(), "dir/a b.go", "abcdef")
	if err != nil || got != "hello\n" {
		t.Fatalf("FileAt = %q, %v, want hello with a final newline", got, err)
	}
}

// Unreadable entries must report why they cannot be read as file content.
func TestFileAtRejectsUnreadableEntries(t *testing.T) {
	for _, tt := range []struct {
		name, response, want string
	}{
		{"large file", `{"type":"file","encoding":"none","content":""}`, "entry is too large to read here"},
		{"directory object", `{"type":"dir"}`, "entry is not a file"},
		{"directory listing", `[{"type":"file","name":"a.go"}]`, "entry is not a file"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, func(*http.Request) *http.Response {
				return jsonResponse(200, tt.response, nil)
			})

			got, err := c.FileAt(context.Background(), "entry", "abcdef")
			if got != "" || err == nil || err.Error() != tt.want {
				t.Errorf("FileAt = %q, %v, want error %q", got, err, tt.want)
			}
		})
	}
}

// A list that stops at the first page would drop issues from the graph without
// an error, so every page the Link header names must be read, in order.
func TestOpenIssuesReadsEveryPage(t *testing.T) {
	var requested []string
	c := newTestClient(t, func(r *http.Request) *http.Response {
		requested = append(requested, r.URL.String())
		switch r.URL.Query().Get("page") {
		case "":
			next := http.Header{"Link": {`<https://api.github.com/repositories/1/issues?state=open&per_page=100&page=2>; rel="next", <https://api.github.com/repositories/1/issues?state=open&per_page=100&page=3>; rel="last"`}}
			return jsonResponse(200, `[{"number":1},{"number":2,"pull_request":{}}]`, next)
		case "2":
			last := http.Header{"Link": {`<https://api.github.com/repositories/1/issues?state=open&per_page=100&page=1>; rel="prev"`}}
			return jsonResponse(200, `[{"number":3}]`, last)
		}
		return jsonResponse(404, `{"message":"Not Found"}`, nil)
	})

	issues, err := c.OpenIssues(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}

	var got []int
	for _, i := range issues {
		got = append(got, i.Number)
	}
	if fmt.Sprint(got) != "[1 3]" {
		t.Errorf("issues = %v, want [1 3] (the pull request left out); requested %q", got, requested)
	}
	if len(requested) != 2 {
		t.Errorf("requested %q, want two pages", requested)
	}
}

// A failed request must fail the call rather than read as an empty list, which
// would look like an issue with no blockers or comments.
func TestFailedRequestIsAnError(t *testing.T) {
	c := newTestClient(t, func(*http.Request) *http.Response {
		return jsonResponse(502, `{"message":"Bad Gateway"}`, nil)
	})

	if _, err := c.BlockedBy(context.Background(), 7); err == nil {
		t.Fatal("BlockedBy succeeded on a 502")
	}
}

// gh, or a wrapper installed as gh, can hold its token where go-gh does not
// look, as long as `gh auth token` gives it out: the client must then use it.
func TestTokenFromGhWhenGoGhFindsNone(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *--secure-storage*) exit 1;; 'auth token'*) echo from-gh;; *) exit 1;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	t.Setenv("GH_HOST", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	var auth string
	c, err := New("o/r", roundTrip(func(r *http.Request) *http.Response {
		auth = r.Header.Get("Authorization")
		return jsonResponse(200, `{"login":"me"}`, nil)
	}), nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.Self(context.Background()); err != nil {
		t.Fatal(err)
	}

	if auth != "token from-gh" {
		t.Errorf("Authorization = %q, want gh's token", auth)
	}
}

// A parent closed as anything but completed would read as a dropped
// requirement to its own parent.
func TestCloseIssueClosesAsCompleted(t *testing.T) {
	var method, path string
	var body map[string]any
	c := newTestClient(t, func(r *http.Request) *http.Response {
		method, path = r.Method, r.URL.Path
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &body); err != nil {
			t.Fatal(err)
		}
		return jsonResponse(200, `{}`, nil)
	})

	if err := c.CloseIssue(context.Background(), 7); err != nil {
		t.Fatal(err)
	}

	if method != "PATCH" || path != "/repos/o/r/issues/7" || body["state"] != "closed" || body["state_reason"] != "completed" {
		t.Errorf("sent %s %s %v, want a PATCH closing issue 7 as completed", method, path, body)
	}
}

// A parent in another repository is not an issue of this one: an
// implementation that takes the last path segment of any URL returns 7.
func TestParentOfReadsOnlyThisRepository(t *testing.T) {
	c := newTestClient(t, func(*http.Request) *http.Response { return jsonResponse(404, `{}`, nil) })
	for url, want := range map[string]int{
		"https://api.github.com/repos/o/r/issues/30":     30,
		"https://api.github.com/repos/other/r/issues/7":  0,
		"https://api.github.com/repos/o/rx/issues/7":     0,
		"https://api.github.com/repos/o/r/issues/7/x":    0,
		"https://api.github.com/repos/o/r/issues/second": 0,
		"": 0,
	} {
		if got := c.ParentOf(Issue{ParentURL: url}); got != want {
			t.Errorf("ParentOf(%q) = %d, want %d", url, got, want)
		}
	}
	if got := c.ParentOf(Issue{Parent: 9}); got != 9 {
		t.Errorf("a GraphQL parent: got %d", got)
	}
}

func TestCreateIssueSendsATypeOnlyWhenGiven(t *testing.T) {
	var bodies []map[string]any
	c := newTestClient(t, func(r *http.Request) *http.Response {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		return jsonResponse(201, `{"number":5}`, nil)
	})
	for _, typ := range []string{"", "Epic"} {
		if _, err := c.CreateIssue(context.Background(), "t", "b", []string{"l"}, typ); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := bodies[0]["type"]; ok || bodies[1]["type"] != "Epic" {
		t.Errorf("requests %v", bodies)
	}
}

func TestAddSubIssuePostsTheChildID(t *testing.T) {
	var path string
	var body map[string]any
	c := newTestClient(t, func(r *http.Request) *http.Response {
		path = r.Method + " " + r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
		return jsonResponse(201, `{}`, nil)
	})
	if err := c.AddSubIssue(context.Background(), 30, 7000); err != nil {
		t.Fatal(err)
	}
	if path != "POST /repos/o/r/issues/30/sub_issues" || body["sub_issue_id"] != float64(7000) {
		t.Errorf("%s %v", path, body)
	}
}

// GitHub answers a type it will not set with an issue that has none, so the
// caller must get the answered issue's type, not the one it asked for.
func TestSetIssueTypePatchesTheTypeAndReturnsTheAnswer(t *testing.T) {
	var method, path, raw string
	answer := `{"number":7,"type":{"name":"Epic"}}`
	c := newTestClient(t, func(r *http.Request) *http.Response {
		method, path = r.Method, r.URL.Path
		b, _ := io.ReadAll(r.Body)
		raw = string(b)
		return jsonResponse(200, answer, nil)
	})

	i, err := c.SetIssueType(context.Background(), 7, "Epic")
	if err != nil {
		t.Fatal(err)
	}
	if method != "PATCH" || path != "/repos/o/r/issues/7" || raw != `{"type":"Epic"}` || i.Type == nil || i.Type.Name != "Epic" {
		t.Errorf("sent %s %s %s, got type %+v", method, path, raw, i.Type)
	}

	answer = `{"number":7,"type":null}`
	if i, err = c.SetIssueType(context.Background(), 7, "Epic"); err != nil || i.Type != nil {
		t.Errorf("dropped type: %+v, %v", i.Type, err)
	}
}
