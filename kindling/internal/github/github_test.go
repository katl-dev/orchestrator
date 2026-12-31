package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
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

// Reject accepting any non-null head repository, or treating a deleted
// repository as local. Repository names are case insensitive.
func TestHeadIn(t *testing.T) {
	for _, tt := range []struct {
		headRepo string
		want     bool
	}{
		{`{"full_name":"O/R"}`, true},
		{`{"full_name":"x/r","fork":false}`, false},
		{`null`, false},
	} {
		var pr PR
		if err := json.Unmarshal([]byte(`{"head":{"repo":`+tt.headRepo+`}}`), &pr); err != nil {
			t.Fatal(err)
		}
		if got := pr.HeadIn("o/r"); got != tt.want {
			t.Errorf("head repo %s: HeadIn = %v, want %v", tt.headRepo, got, tt.want)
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
	return newAppTestClient(t, func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/repos/o/r/installation":
			return jsonResponse(200, `{"id":34}`, nil)
		case "/app/installations/34/access_tokens":
			return installationResponse(t, "test", time.Now().Add(time.Hour))
		default:
			return rt(r)
		}
	})
}

func jsonResponse(status int, body string, header http.Header) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	header.Set("Content-Type", "application/json")
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

// Reject paging through the closed PR history or using the absent merged
// field to decide whether a listed pull request merged.
func TestRecentClosedPRsReadsOnePage(t *testing.T) {
	calls := 0
	c := newTestClient(t, func(r *http.Request) *http.Response {
		calls++
		const want = "/repos/o/r/pulls?state=closed&sort=updated&direction=desc&per_page=100"
		if r.Method != http.MethodGet || r.URL.RequestURI() != want {
			t.Errorf("request = %s %s, want GET %s", r.Method, r.URL.RequestURI(), want)
			return jsonResponse(http.StatusNotFound, `{}`, nil)
		}
		header := http.Header{"Link": {`<https://api.github.com/repos/o/r/pulls?page=2>; rel="next"`}}
		return jsonResponse(http.StatusOK, `[{"number":70,"merged_at":"2026-12-01T00:00:00Z"},{"number":69,"merged_at":null}]`, header)
	})
	prs, err := c.RecentClosedPRs(context.Background())
	if err != nil || calls != 1 || len(prs) != 2 || !prs[0].Merged || prs[1].Merged {
		t.Fatalf("RecentClosedPRs = %+v, %v after %d requests", prs, err, calls)
	}
}

// Reject returning only the first page of label history, which could hide a
// later add by another actor.
func TestIssueEvents(t *testing.T) {
	c := newTestClient(t, func(r *http.Request) *http.Response {
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /repos/o/r/issues/70/events?per_page=100":
			header := http.Header{"Link": {`<https://api.github.com/repos/o/r/issues/70/events?per_page=100&page=2>; rel="next"`}}
			return jsonResponse(http.StatusOK, `[{"event":"labeled","actor":{"login":"kindling"},"label":{"name":"area/x"},"created_at":"2026-12-01T00:00:00Z"}]`, header)
		case "GET /repos/o/r/issues/70/events?per_page=100&page=2":
			return jsonResponse(http.StatusOK, `[{"event":"labeled","actor":{"login":"maintainer"},"label":{"name":"area/x"},"created_at":"2026-12-02T00:00:00Z"}]`, nil)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			return jsonResponse(http.StatusNotFound, `{}`, nil)
		}
	})
	want := []IssueEvent{
		{Event: "labeled", Actor: User{Login: "kindling"}, Label: Label{Name: "area/x"}, CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		{Event: "labeled", Actor: User{Login: "maintainer"}, Label: Label{Name: "area/x"}, CreatedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)},
	}
	got, err := c.IssueEvents(context.Background(), 70)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("IssueEvents = %+v, %v, want %+v", got, err, want)
	}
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

// An entry from before the commit or observed for a different head cannot
// establish a failure on this one. An add at the same second is current.
func TestMergeQueueEntryTested(t *testing.T) {
	committed := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name  string
		added time.Time
		head  string
		want  bool
	}{
		{"before commit", committed.Add(-time.Second), "current", false},
		{"different head", committed.Add(time.Second), "other", false},
		{"no entry", time.Time{}, "current", false},
		{"at commit", committed, "current", true},
		{"after commit", committed.Add(time.Second), "current", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := MergeQueueState{Added: tt.added, HeadOID: "current", HeadDate: committed}
			if got := s.EntryTested(tt.head); got != tt.want {
				t.Errorf("EntryTested = %t, want %t", got, tt.want)
			}
		})
	}
}

// Using an exact branch name or an unbounded PR prefix can select the wrong
// group. An earlier run of the right group can also have been superseded.
func TestMergeGroupJobsSelectsNewestRunsForEntry(t *testing.T) {
	since := time.Date(2026, 12, 1, 12, 34, 56, 0, time.FixedZone("east", 3600))
	c := newTestClient(t, func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/repos/o/r/actions/runs":
			query := r.URL.Query()
			if query.Get("event") != "merge_group" || query.Get("created") != ">=2026-12-01T11:34:56Z" ||
				query.Get("per_page") != "100" || query.Has("branch") || query.Has("head_sha") {
				t.Errorf("runs query = %v", query)
			}
			// Return even the out-of-window run so the client's date check is tested.
			return jsonResponse(200, `{"workflow_runs":[
  {"id":43,"workflow_id":8,"head_branch":"gh-readonly-queue/main/pr-70-0123abcd","head_sha":"newest-group","path":".github/workflows/docs.yml","created_at":"2026-12-01T11:34:56Z"},
  {"id":42,"workflow_id":5,"head_branch":"gh-readonly-queue/main/pr-70-0123abcd","head_sha":"earlier-group","path":".github/workflows/ci.yml@refs/heads/main","created_at":"2026-12-01T11:35:10Z"},
  {"id":39,"workflow_id":5,"head_branch":"gh-readonly-queue/main/pr-70-0246ace0","created_at":"2026-12-01T11:34:56Z"},
  {"id":48,"workflow_id":5,"head_branch":"gh-readonly-queue/main/pr-700-0123abcd","head_sha":"other-pr","created_at":"2026-12-01T11:35:20Z"},
  {"id":41,"workflow_id":6,"head_branch":"gh-readonly-queue/main/pr-70-0123abcd","created_at":"2026-12-01T11:34:55Z"},
  {"id":38,"workflow_id":7,"head_branch":"gh-readonly-queue/main/pr-7-0123abcd","created_at":"2026-12-01T11:34:56Z"}
]}`, nil)
		case "/repos/o/r/actions/runs/42/jobs":
			return jsonResponse(200, `{"jobs":[{"name":"checks","status":"completed","conclusion":"success"}]}`, nil)
		case "/repos/o/r/actions/runs/39/jobs":
			return jsonResponse(200, `{"jobs":[{"name":"checks","status":"completed","conclusion":"failure"}]}`, nil)
		case "/repos/o/r/actions/runs/43/jobs":
			return jsonResponse(200, `{"jobs":[{"name":"docs","status":"completed","conclusion":"success"}]}`, nil)
		default:
			t.Errorf("unexpected request %s", r.URL)
			return jsonResponse(404, `{"message":"Not Found"}`, nil)
		}
	})

	runs, groupSHA, err := c.MergeGroupJobs(context.Background(), "main", 70, since)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("merge-group runs = %+v, want two", runs)
	}
	if run := runs[0]; run.ID != 42 || run.HeadSHA != "earlier-group" || run.Path != ".github/workflows/ci.yml" ||
		len(run.Jobs) != 1 || run.Jobs[0].Name != "checks" || run.Jobs[0].Conclusion != "success" {
		t.Errorf("first merge-group run = %+v, want checks from its own workflow revision", run)
	}
	if run := runs[1]; run.ID != 43 || run.HeadSHA != "newest-group" || run.Path != ".github/workflows/docs.yml" ||
		len(run.Jobs) != 1 || run.Jobs[0].Name != "docs" || run.Jobs[0].Conclusion != "success" {
		t.Errorf("second merge-group run = %+v, want docs from its own workflow revision", run)
	}
	if groupSHA != "newest-group" {
		t.Errorf("merge-group head SHA = %q, want newest-group", groupSHA)
	}
}

// Stopping at page one hides the real failure. A failed later page must
// also prevent callers from acting on an incomplete run.
func TestMergeGroupJobsReadsEveryJobPage(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
	}{
		{name: "success", status: http.StatusOK},
		{name: "unavailable second page", status: http.StatusNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, func(r *http.Request) *http.Response {
				switch r.URL.RequestURI() {
				case "/repos/o/r/actions/runs?created=%3E%3D2026-12-01T00%3A00%3A00Z&event=merge_group&per_page=100":
					return jsonResponse(200, `{"workflow_runs":[{"id":42,"workflow_id":5,"head_branch":"gh-readonly-queue/main/pr-70-0123abcd","created_at":"2026-12-01T00:00:00Z"}]}`, nil)
				case "/repos/o/r/actions/runs/42/jobs?per_page=100":
					return jsonResponse(200, `{"jobs":[{"name":"checks","status":"completed","conclusion":"cancelled"}]}`,
						http.Header{"Link": {`<https://api.github.com/repos/o/r/actions/runs/42/jobs?page=2&per_page=100>; rel="next"`}})
				case "/repos/o/r/actions/runs/42/jobs?page=2&per_page=100":
					if tt.status != http.StatusOK {
						return jsonResponse(tt.status, `{"message":"Not Found"}`, nil)
					}
					return jsonResponse(200, `{"jobs":[{"name":"integration","status":"completed","conclusion":"failure"}]}`, nil)
				default:
					t.Errorf("unexpected request %s", r.URL)
					return jsonResponse(404, `{"message":"Not Found"}`, nil)
				}
			})

			since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			runs, _, err := c.MergeGroupJobs(context.Background(), "main", 70, since)
			if tt.status != http.StatusOK {
				if !IsNotFound(err) || len(runs) != 0 {
					t.Fatalf("runs = %+v, error = %v, want no runs and a not-found error", runs, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := []Job{
				{Name: "checks", Status: "completed", Conclusion: "cancelled"},
				{Name: "integration", Status: "completed", Conclusion: "failure"},
			}
			if len(runs) != 1 || runs[0].ID != 42 || !slices.Equal(runs[0].Jobs, want) {
				t.Errorf("runs = %+v, want one run with jobs %+v in order", runs, want)
			}
		})
	}
}

func TestFailureAnnotationsReadsAllFailureMessages(t *testing.T) {
	c := newTestClient(t, func(r *http.Request) *http.Response {
		switch r.URL.RequestURI() {
		case "/repos/o/r/check-runs/42/annotations?per_page=100":
			return jsonResponse(200, `[{"annotation_level":"warning","message":"warning"},{"annotation_level":"failure","message":"time limit reached"}]`,
				http.Header{"Link": {`<https://api.github.com/repos/o/r/check-runs/42/annotations?page=2>; rel="next"`}})
		case "/repos/o/r/check-runs/42/annotations?page=2":
			return jsonResponse(200, `[{"annotation_level":"failure","message":"job interrupted"}]`, nil)
		case "/repos/o/r/check-runs/43/annotations?per_page=100":
			return jsonResponse(403, `{"message":"Resource not accessible by integration"}`, nil)
		default:
			t.Errorf("unexpected request %s", r.URL)
			return jsonResponse(404, `{"message":"Not Found"}`, nil)
		}
	})
	messages, err := c.FailureAnnotations(context.Background(), 42)
	if err != nil || !slices.Equal(messages, []string{"time limit reached", "job interrupted"}) {
		t.Errorf("annotations = %q, %v", messages, err)
	}
	if _, err := c.FailureAnnotations(context.Background(), 43); !IsRefused(err) {
		t.Errorf("annotation error = %v, want refusal", err)
	}
}

// Deduplication by workflow applies to merge groups. Ordinary CI still reads
// all the runs that GitHub lists for the head, even from the same workflow.
func TestJobsReadsEveryRunForHead(t *testing.T) {
	c := newTestClient(t, func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/repos/o/r/actions/runs":
			query := r.URL.Query()
			if query.Get("head_sha") != "head" || query.Get("per_page") != "100" || query.Has("event") {
				t.Errorf("runs query = %v", query)
			}
			return jsonResponse(200, `{"workflow_runs":[{"id":5,"workflow_id":2},{"id":3,"workflow_id":2}]}`, nil)
		case "/repos/o/r/actions/runs/5/jobs":
			return jsonResponse(200, `{"jobs":[{"name":"checks","conclusion":"success"}]}`, nil)
		case "/repos/o/r/actions/runs/3/jobs":
			return jsonResponse(200, `{"jobs":[{"name":"checks","conclusion":"failure"}]}`, nil)
		default:
			t.Errorf("unexpected request %s", r.URL)
			return jsonResponse(404, `{"message":"Not Found"}`, nil)
		}
	})

	jobs, err := c.Jobs(context.Background(), "head")
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 || jobs[0].Conclusion != "success" || jobs[1].Conclusion != "failure" {
		t.Errorf("head jobs = %+v, want both runs in the listed order", jobs)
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

func TestCreateIssueSendsTypeAndFieldValuesOnlyWhenGiven(t *testing.T) {
	var bodies []map[string]any
	c := newTestClient(t, func(r *http.Request) *http.Response {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		return jsonResponse(201, `{"number":5}`, nil)
	})
	ctx := context.Background()
	if _, err := c.CreateIssue(ctx, "t", "b", []string{"l"}, "", nil, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateIssue(ctx, "t", "b", []string{"l"}, "Epic", map[int64]string{8000: "p1"}, 4); err != nil {
		t.Fatal(err)
	}
	if _, ok := bodies[0]["milestone"]; ok || bodies[1]["milestone"] != float64(4) {
		t.Errorf("milestone requests = %v", bodies)
	}
	if _, ok := bodies[0]["type"]; ok || bodies[1]["type"] != "Epic" {
		t.Errorf("requests %v", bodies)
	}
	if _, ok := bodies[0]["issue_field_values"]; ok {
		t.Errorf("sent field values with no selection: %v", bodies[0])
	}
	values, ok := bodies[1]["issue_field_values"].([]any)
	if !ok || len(values) != 1 {
		t.Fatalf("want one field value in %v", bodies[1])
	}
	value, ok := values[0].(map[string]any)
	if !ok || value["field_id"] != float64(8000) || value["value"] != "p1" {
		t.Errorf("field value = %v, want numeric ID 8000 and p1", values[0])
	}
}

// Reject querying the field definitions for a REST issue that already names
// its fields.
func TestIssueWithFieldNamesNeedsNoLookup(t *testing.T) {
	c := newTestClient(t, func(r *http.Request) *http.Response {
		if r.Method != "GET" || r.URL.Path != "/repos/o/r/issues/7" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			return jsonResponse(404, `{}`, nil)
		}
		return jsonResponse(200, `{"number":7,"issue_field_values":[{"issue_field_id":8000,"issue_field_name":"Priority","single_select_option":{"name":"p1"}}]}`, nil)
	})
	i, err := c.Issue(context.Background(), 7)
	if err != nil || i.FieldOption("Priority") != "p1" {
		t.Fatalf("Priority = %q, error = %v, want p1", i.FieldOption("Priority"), err)
	}
}

// Reject decoding every REST value as a string or reading a date as text.
func TestIssueFieldText(t *testing.T) {
	c := newTestClient(t, func(r *http.Request) *http.Response {
		if r.Method == "POST" && r.URL.Path == "/graphql" {
			return jsonResponse(200, `{"data":{"repository":{"issueFields":{"nodes":[
				{"__typename":"IssueFieldText","fullDatabaseId":"8001","name":"Pull request"}
			]}}}}`, nil)
		}
		if r.Method != "GET" || r.URL.Path != "/repos/o/r/issues/7" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			return jsonResponse(404, `{}`, nil)
		}
		return jsonResponse(200, `{"number":7,"issue_field_values":[
			{"issue_field_id":8001,"data_type":"text","value":"https://github.com/o/r/pull/70"},
			{"issue_field_id":8002,"issue_field_name":"Points","data_type":"number","value":42},
			{"issue_field_id":8003,"issue_field_name":"Due date","data_type":"date","value":"2026-12-31"}
		]}`, nil)
	})
	i, err := c.Issue(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if byName, byID := i.FieldText("Pull request"), i.FieldTextByID(8001); byName != "https://github.com/o/r/pull/70" || byID != byName {
		t.Errorf("Pull request by name = %q and by ID = %q, want its URL in both", byName, byID)
	}
	if number, date := i.FieldText("Points"), i.FieldTextByID(8003); number != "" || date != "" {
		t.Errorf("number = %q, date = %q as text, want both empty", number, date)
	}
}

// Reject choosing the first matching field name without checking its type.
func TestIssueFieldIDsMatchType(t *testing.T) {
	c := newTestClient(t, func(r *http.Request) *http.Response {
		var body struct{ Query string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
			!strings.Contains(body.Query, "__typename") || !strings.Contains(body.Query, "... on IssueFieldText") {
			t.Errorf("want a typed lookup including text fields, got %q (%v)", body.Query, err)
		}
		return jsonResponse(200, `{"data":{"repository":{"issueFields":{"nodes":[
			{"__typename":"IssueFieldSingleSelect","fullDatabaseId":"8000","name":"Pull request","options":[{"name":"p1"}]},
			{"__typename":"IssueFieldText","fullDatabaseId":"8001","name":"Pull request"},
			{"__typename":"IssueFieldText","fullDatabaseId":"8002","name":"Priority"},
			{"__typename":"IssueFieldSingleSelect","fullDatabaseId":"8003","name":"Priority","options":[{"name":"p1"}]},
			{"__typename":"IssueFieldSingleSelect","fullDatabaseId":"8004","name":"Select only","options":[]}
		]}}}}`, nil)
	})
	if id, err := c.TextFieldID(t.Context(), "Pull request"); id != 8001 || err != nil {
		t.Errorf("text ID = %d, error = %v, want 8001", id, err)
	}
	if id, err := c.SingleSelectFieldID(t.Context(), "Priority", "p1"); id != 8003 || err != nil {
		t.Errorf("single-select ID = %d, error = %v, want 8003", id, err)
	}
	if _, err := c.TextFieldID(t.Context(), "Select only"); err == nil || !strings.Contains(err.Error(), "Select only") {
		t.Errorf("text lookup of a single-select field should report the missing text field, got %v", err)
	}
}

// Reject a replacement request or trusting a successful status without the
// requested field value in the response.
func TestSetIssueField(t *testing.T) {
	const url = "https://github.com/o/r/pull/70"
	for _, tc := range []struct {
		name, response string
		wantError      bool
	}{
		{"confirmed", `[{"issue_field_id":8001,"data_type":"text","value":"https://github.com/o/r/pull/70"}]`, false},
		{"dropped", `[{"issue_field_id":8002,"data_type":"text","value":"https://github.com/o/r/pull/70"}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, func(r *http.Request) *http.Response {
				if r.Method != "POST" || r.URL.Path != "/repos/o/r/issues/7/issue-field-values" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				var body struct {
					Values []struct {
						ID    int64  `json:"field_id"`
						Value string `json:"value"`
					} `json:"issue_field_values"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Values) != 1 || body.Values[0].ID != 8001 || body.Values[0].Value != url {
					t.Errorf("field request = %+v, error = %v, want numeric ID 8001 and the URL", body, err)
				}
				return jsonResponse(200, tc.response, nil)
			})
			err := c.SetIssueField(t.Context(), 7, 8001, url)
			if (err != nil) != tc.wantError {
				t.Errorf("SetIssueField error = %v, want error %t", err, tc.wantError)
			}
		})
	}
}

// Reject resolving missing names only on single reads or looking up metadata
// separately for each issue in a list.
func TestRESTIssueListsResolveFieldNames(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		read func(*Client) ([]Issue, error)
	}{
		{"open issues", func(c *Client) ([]Issue, error) { return c.OpenIssues(ctx, nil) }},
		{"items", func(c *Client) ([]Issue, error) { return c.Items(ctx, time.Time{}) }},
		{"sub-issues", func(c *Client) ([]Issue, error) { return c.SubIssues(ctx, 7) }},
		{"blockers", func(c *Client) ([]Issue, error) { return c.BlockedBy(ctx, 7) }},
		{"dependants", func(c *Client) ([]Issue, error) { return c.Blocking(ctx, 7) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookups := 0
			c := newTestClient(t, func(r *http.Request) *http.Response {
				switch {
				case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues"):
					return jsonResponse(200, `[
						{"number":5,"issue_field_values":[{"issue_field_id":8000,"single_select_option":{"name":"p1"}}]},
						{"number":6,"issue_field_values":[{"issue_field_id":8000,"single_select_option":{"name":"p3"}}]}
					]`, nil)
				case r.Method == "POST" && r.URL.Path == "/graphql":
					var request struct{ Query string }
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !strings.Contains(request.Query, "issueFields(") {
						t.Errorf("unexpected GraphQL request %q (%v)", request.Query, err)
					}
					lookups++
					return jsonResponse(200, `{"data":{"repository":{"issueFields":{"nodes":[{"fullDatabaseId":"8000","name":"Priority"}]}}}}`, nil)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					return jsonResponse(404, `{}`, nil)
				}
			})
			issues, err := tc.read(c)
			if err != nil || len(issues) != 2 {
				t.Fatalf("issues = %+v, error = %v, want two issues", issues, err)
			}
			if lookups != 1 || issues[0].FieldOption("Priority") != "p1" || issues[1].FieldOption("Priority") != "p3" {
				t.Errorf("issues = %+v after %d lookups, want p1 and p3 after one lookup", issues, lookups)
			}
		})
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

// An old merge can have a newer updated time, so the first page alone cannot
// establish the previous merge boundary of a reopened issue. Foreign merges
// also belong in the history, because their commits still have PR numbers.
func TestMergedPRsPages(t *testing.T) {
	calls := 0
	c := newTestClient(t, func(r *http.Request) *http.Response {
		calls++
		if calls == 1 {
			return jsonResponse(http.StatusOK, `[{"number":90,"head":{"ref":"kindling/issue-7","repo":{"full_name":"x/r","fork":true}},"base":{"ref":"main"},"merge_commit_sha":"second","merged_at":"2026-12-02T00:00:00Z"},{"number":80,"merged_at":null}]`, http.Header{"Link": {`<https://api.github.com/repos/o/r/pulls?page=2>; rel="next"`}})
		}
		if calls == 2 && r.URL.Query().Get("page") == "2" {
			return jsonResponse(http.StatusOK, `[{"number":70,"head":{"ref":"kindling/issue-7"},"base":{"ref":"main"},"merge_commit_sha":"first","merged_at":"2026-11-15T00:00:00Z"}]`, nil)
		}
		t.Errorf("unexpected request %s", r.URL)
		return jsonResponse(http.StatusNotFound, `{}`, nil)
	})
	prs, err := c.MergedPRs(context.Background())
	if err != nil || calls != 2 || len(prs) != 2 || prs[1].Number != 70 || prs[1].MergeCommitSHA != "first" ||
		prs[1].Head.Ref != "kindling/issue-7" || prs[1].MergedAt == nil || !prs[1].Merged {
		t.Fatalf("MergedPRs = %+v, %v after %d pages", prs, err, calls)
	}
}
