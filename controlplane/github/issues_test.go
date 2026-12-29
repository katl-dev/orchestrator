package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Lookup must read every page and exclude fork PRs, including a newer closed
// fork PR with the same branch name.
func TestClosingPullRequestsReadsEveryPageOfThisRepository(t *testing.T) {
	api := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		if req.Variables.Number == 8 {
			_, _ = w.Write([]byte(`{"data":{"repository":{"issue":null}}}`))
			return
		}
		if req.Variables.Number != 7 || !strings.Contains(req.Query, "includeClosedPrs: true") {
			t.Errorf("closing lookup = %d, %s", req.Variables.Number, req.Query)
		}
		if req.Variables.After == nil {
			_, _ = w.Write([]byte(`{"data":{"repository":{"issue":{"closedByPullRequestsReferences":{
				"nodes":[{"number":41,"state":"OPEN","repository":{"nameWithOwner":"o/r"}},
					{"number":44,"state":"MERGED","merged":true,"repository":{"nameWithOwner":"o/other"}}],
				"pageInfo":{"hasNextPage":true,"endCursor":"cursor"}
			}}}}}`))
			return
		}
		if *req.Variables.After != "cursor" {
			t.Errorf("next cursor = %q", *req.Variables.After)
		}
		_, _ = w.Write([]byte(`{"data":{"repository":{"issue":{"closedByPullRequestsReferences":{
			"nodes":[{"number":42,"state":"MERGED","merged":true,"baseRefName":"trunk","mergeCommit":{"oid":"squash"},
				"isCrossRepository":true,"repository":{"nameWithOwner":"O/R"}}],
			"pageInfo":{"hasNextPage":false}
		}}}}}`))
	})
	prs, err := api.ClosingPullRequests(t.Context(), 7)
	if err != nil || len(prs) != 2 || prs[0].Number != 41 || prs[1].Number != 42 || !prs[1].Merged ||
		prs[1].BaseRef != "trunk" || prs[1].MergeOID != "squash" {
		t.Fatalf("closing PRs = %+v (error %v)", prs, err)
	}
	if _, err := api.ClosingPullRequests(t.Context(), 8); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absent issue = %v", err)
	}
}

func TestBranchPullRequestsReadsAllStatesAndPages(t *testing.T) {
	api := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		if req.Variables.Branch != "seter/issue-7" ||
			!strings.Contains(req.Query, "headRefName: $branch, states: [OPEN, CLOSED, MERGED]") ||
			!strings.Contains(req.Query, "baseRefName") ||
			!strings.Contains(req.Query, "isCrossRepository") {
			t.Errorf("branch lookup = %q, %s", req.Variables.Branch, req.Query)
		}
		if req.Variables.After == nil {
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{
				"nodes":[{"number":41,"state":"OPEN","baseRefName":"release/1","headRefOid":"one","isCrossRepository":false},
					{"number":44,"state":"OPEN","headRefOid":"fork-open","isCrossRepository":true}],
				"pageInfo":{"hasNextPage":true,"endCursor":"cursor"}
			}}}}`))
			return
		}
		if *req.Variables.After != "cursor" {
			t.Errorf("next cursor = %q", *req.Variables.After)
		}
		_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{
			"nodes":[{"number":42,"state":"MERGED","headRefOid":"two","merged":true,"isCrossRepository":false},
				{"number":45,"state":"CLOSED","headRefOid":"fork-closed","isCrossRepository":true}],
			"pageInfo":{"hasNextPage":false}
		}}}}`))
	})
	prs, err := api.BranchPullRequests(t.Context(), "seter/issue-7")
	if err != nil || len(prs) != 2 || prs[0].Number != 41 || prs[0].BaseRef != "release/1" ||
		prs[1].Number != 42 || !prs[1].Merged || prs[1].HeadOID != "two" {
		t.Fatalf("BranchPullRequests = (%+v, %v)", prs, err)
	}
}

// Reject limiting the timeline to its first page or reordering events that
// have equal timestamps, including the comment used to order a label removal.
func TestIssueTimelinePreservesOrderAcrossPages(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/issues/70/timeline" || query.Get("per_page") != "100" {
			t.Errorf("unexpected timeline request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		if query.Get("page") == "2" {
			_, _ = w.Write([]byte(`[
				{"id":42,"event":"unlabeled","label":{"name":"seter/action-needed"},"created_at":"2026-12-07T21:00:00Z"},
				{"id":43,"event":"milestoned","milestone":{"title":"next-release"},"actor":{"id":16},"created_at":"2026-12-07T21:00:00Z"}
			]`))
			return
		}
		query.Set("page", "2")
		w.Header().Set("Link", fmt.Sprintf(`<%s%s?%s>; rel="next"`, api.baseURL, r.URL.Path, query.Encode()))
		_, _ = w.Write([]byte(`[{"id":70,"event":"commented","created_at":"2026-12-07T21:00:00Z"}]`))
	}
	got, err := api.IssueTimeline(t.Context(), 70)
	at := time.Date(2026, 12, 7, 21, 0, 0, 0, time.UTC)
	removal := IssueEvent{ID: 42, Event: "unlabeled", CreatedAt: at}
	removal.Label.Name = "seter/action-needed"
	assignment := IssueEvent{ID: 43, Event: "milestoned", CreatedAt: at}
	assignment.Actor.ID = 16
	assignment.Milestone.Title = "next-release"
	want := []IssueEvent{{ID: 70, Event: "commented", CreatedAt: at}, removal, assignment}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("IssueTimeline = (%+v, %v), want %+v", got, err, want)
	}
}

// Reject omitting the field or sending zero when clearing a milestone.
func TestSetIssueMilestoneSendsExplicitNull(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		var data map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			t.Error(err)
		}
		if r.Method != http.MethodPatch || r.URL.Path != "/repos/o/r/issues/7" ||
			len(data) != 1 || string(data["milestone"]) != "null" {
			t.Errorf("milestone write = %s %s %s", r.Method, r.URL.Path, data["milestone"])
		}
		w.WriteHeader(http.StatusOK)
	}
	if err := api.SetIssueMilestone(t.Context(), 7, 0); err != nil {
		t.Fatal(err)
	}
}

// Reject writing before the live read, comparing case-sensitively or treating a failed read as absent.
func TestEnsureLabel(t *testing.T) {
	for _, test := range []struct {
		name, current           string
		readStatus, writeStatus int
		wantWrites              int32
		wantError               bool
	}{
		{name: "present", current: "vmtest"},
		{name: "present in different case", current: "VMtest"},
		{name: "absent", current: "unrelated", wantWrites: 1},
		{name: "failed read", readStatus: http.StatusServiceUnavailable, wantError: true},
		{name: "failed write", writeStatus: http.StatusServiceUnavailable, wantWrites: 1, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := fakeGitHub(t, false, nil)
			var reads, writes atomic.Int32
			api.rest = func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/o/r/issues/41/labels" {
					t.Errorf("unexpected label path %s", r.URL)
					http.NotFound(w, r)
					return
				}
				switch r.Method {
				case http.MethodGet:
					reads.Add(1)
					if test.readStatus != 0 {
						w.WriteHeader(test.readStatus)
						return
					}
					labels := []map[string]string{}
					if test.current != "" {
						labels = append(labels, map[string]string{"name": test.current})
					}
					reply(t, w, labels)
				case http.MethodPost:
					writes.Add(1)
					var body struct{ Labels []string }
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
						!slices.Equal(body.Labels, []string{"vmtest"}) || reads.Load() != 1 {
						t.Errorf("label POST sent after %d reads with body %+v, error %v", reads.Load(), body, err)
					}
					if test.writeStatus != 0 {
						w.WriteHeader(test.writeStatus)
					}
				default:
					t.Errorf("unexpected label method %s", r.Method)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}
			err := api.EnsureLabel(t.Context(), 41, "vmtest")
			if (err != nil) != test.wantError || reads.Load() != 1 || writes.Load() != test.wantWrites {
				t.Fatalf("EnsureLabel returned %v after %d reads and %d writes", err, reads.Load(), writes.Load())
			}
		})
	}
}

// Reject losing the label's URL escaping or treating every failure as absence.
func TestRemoveLabel(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			api := fakeGitHub(t, false, nil)
			api.rest = func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete || r.URL.EscapedPath() != "/repos/o/r/issues/41/labels/priority%2Fp1%20%23" {
					t.Errorf("unexpected label request %s %s", r.Method, r.URL)
				}
				w.WriteHeader(status)
			}
			if err := api.RemoveLabel(t.Context(), 41, "priority/p1 #"); (err != nil) != (status == http.StatusServiceUnavailable) {
				t.Fatalf("RemoveLabel after HTTP %d = %v", status, err)
			}
		})
	}
}

func TestCloseIssueSetsCompleted(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		var data map[string]string
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			t.Error(err)
		}
		if r.Method != http.MethodPatch || r.URL.Path != "/repos/o/r/issues/7" ||
			data["state"] != "closed" || data["state_reason"] != "completed" {
			t.Errorf("issue write = %s %s %v", r.Method, r.URL.Path, data)
		}
		w.WriteHeader(http.StatusOK)
	}
	if err := api.CloseIssue(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
}

func TestEditIssueBodyWritesOnlyTheBody(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		var data map[string]string
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			t.Error(err)
		}
		if r.Method != http.MethodPatch || r.URL.Path != "/repos/o/r/issues/7" ||
			len(data) != 1 || data["body"] != "Revised scope" {
			t.Errorf("issue write = %s %s %v", r.Method, r.URL.Path, data)
		}
		w.WriteHeader(http.StatusOK)
	}
	if err := api.EditIssueBody(t.Context(), 7, "Revised scope"); err != nil {
		t.Fatal(err)
	}
}

// Reject returning a partial issue snapshot during a transient history failure.
// An explicit denial of history still leaves the ordinary fields readable.
func TestIssueReadsRetryEditHistoryFailure(t *testing.T) {
	for _, name := range []string{"single", "listed"} {
		t.Run(name, func(t *testing.T) {
			var stage atomic.Int32
			api := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
				issue := map[string]any{
					"number": 7, "state": "OPEN", "body": "Source text", "issueFieldValues": map[string]any{},
				}
				repo := map[string]any{"issue": issue}
				path := []any{"repository", "issue", "userContentEdits"}
				if strings.HasPrefix(req.Query, "query Issues(") {
					repo = map[string]any{"issues": map[string]any{"nodes": []any{issue}}}
					path = []any{"repository", "issues", "nodes", 0, "userContentEdits"}
				}
				response := map[string]any{"data": map[string]any{"repository": repo}}
				switch stage.Load() {
				case 0:
					issue["userContentEdits"] = nil
					response["errors"] = []any{map[string]any{"message": "edit history resolver unavailable", "path": path}}
				case 1:
					issue["userContentEdits"] = map[string]any{"totalCount": 0, "nodes": []any{}}
				case 2:
					issue["userContentEdits"] = nil
					response["errors"] = []any{map[string]any{"type": "FORBIDDEN", "message": "edit history inaccessible", "path": path}}
				}
				reply(t, w, response)
			})
			cache := NewCache(api.Client, nil, nil)
			read := func() (Issue, error) {
				if name == "single" {
					return cache.RefreshIssue(t.Context(), 7)
				}
				issues, _, err := api.ChangedIssues(t.Context(), time.Time{})
				if err != nil {
					return Issue{}, err
				}
				if len(issues) != 1 {
					t.Fatalf("listed issues = %v, want one", issues)
				}
				return issues[0], nil
			}
			if issue, err := read(); err == nil || !strings.Contains(err.Error(), "edit history resolver unavailable") {
				t.Fatalf("transient history failure returned (%+v, %v)", issue, err)
			}
			stage.Store(1)
			if issue, err := read(); err != nil || issue.Body != "Source text" || issue.BodyHistory == nil {
				t.Fatalf("after transient failure: (%+v, %v)", issue, err)
			}
			stage.Store(2)
			if issue, err := read(); err != nil || issue.Body != "Source text" || issue.BodyHistory != nil {
				t.Fatalf("forbidden history: (%+v, %v)", issue, err)
			}
		})
	}
}

// Reject using the App's installation identity for authorship, treating PRs
// as issues, or stopping at the first page.
func TestAppIssuesSinceReadsAppIssuesAcrossPages(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	since := api.now.Add(-5 * time.Minute)
	var appReads atomic.Int32
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app":
			appReads.Add(1)
			reply(t, w, map[string]any{"id": 42, "slug": "seter"})
		case "/users/seter[bot]":
			reply(t, w, map[string]int{"id": 99})
		case "/repos/o/r/issues":
			query := r.URL.Query()
			if r.Method != http.MethodGet || query.Get("state") != "all" ||
				query.Get("creator") != "seter[bot]" || query.Get("since") != since.Format(time.RFC3339) {
				t.Errorf("lookup = %s %s", r.Method, r.URL)
			}
			if query.Get("page") == "2" {
				_, _ = w.Write([]byte(`[{"number":8,"state":"closed","user":{"id":99},"body":"second"}]`))
				return
			}
			query.Set("page", "2")
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?%s>; rel="next"`, api.baseURL, r.URL.Path, query.Encode()))
			_, _ = w.Write([]byte(`[
				{"number":3,"state":"open","user":{"id":99},"body":"first"},
				{"number":4,"user":{"id":99},"pull_request":{}},
				{"number":5,"user":{"id":99},"pull_request":null},
				{"number":6,"user":{"id":42}},
				{"number":7,"user":null}]`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}
	if id, err := api.AppAccountID(t.Context()); err != nil || id != 99 {
		t.Fatalf("App account = (%d, %v)", id, err)
	}
	got, err := api.AppIssuesSince(t.Context(), since)
	if err != nil || len(got) != 2 || got[0].Number != 3 || got[0].Body != "first" ||
		got[1].Number != 8 || got[1].State != "CLOSED" || got[1].Author.ID != 99 || appReads.Load() != 1 {
		t.Fatalf("AppIssuesSince = (%+v, %v), App reads = %d", got, err, appReads.Load())
	}
}

// Reject sending the canonical issue number in the database ID field.
func TestCloseIssueAsDuplicateReadsCanonicalDatabaseID(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	requests := make(chan string, 2)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		select {
		case requests <- r.Method + " " + r.URL.Path:
		default:
			t.Errorf("unexpected extra request: %s %s", r.Method, r.URL.Path)
		}
		if r.Method == http.MethodGet {
			reply(t, w, map[string]int64{"number": 7, "id": 5000000007})
			return
		}
		var data struct {
			State       string `json:"state"`
			Reason      string `json:"state_reason"`
			DuplicateID int64  `json:"duplicate_issue_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil ||
			data.State != "closed" || data.Reason != "duplicate" || data.DuplicateID != 5000000007 {
			t.Errorf("duplicate close = %+v, decode error = %v", data, err)
		}
		w.WriteHeader(http.StatusOK)
	}
	if err := api.CloseIssueAsDuplicate(t.Context(), 8, 7); err != nil {
		t.Fatal(err)
	}
	var got []string
	for range 2 {
		select {
		case request := <-requests:
			got = append(got, request)
		default:
		}
	}
	if !slices.Equal(got, []string{"GET /repos/o/r/issues/7", "PATCH /repos/o/r/issues/8"}) {
		t.Errorf("requests = %v", got)
	}
}

func TestIssueAndCommentWritesUseRepositoryNumbers(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		var data map[string]string
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			t.Error(err)
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /repos/o/r/issues":
			if data["title"] != "Control" || data["body"] != "Marker" {
				t.Errorf("issue payload = %v", data)
			}
			if _, exists := data["issue_field_values"]; exists {
				t.Errorf("create without fields sent issue_field_values: %v", data)
			}
			if _, exists := data["milestone"]; exists {
				t.Errorf("create without a milestone sent milestone: %v", data)
			}
			reply(t, w, map[string]int64{"number": 7, "id": 5000000007})
		case "POST /repos/o/r/issues/7/comments":
			if data["body"] != "Duplicate" {
				t.Errorf("comment payload = %v", data)
			}
			reply(t, w, map[string]int64{"id": 5000000012})
		case "PATCH /repos/o/r/issues/7":
			if data["state"] != "open" || data["state_reason"] != "" {
				t.Errorf("reopen payload = %v", data)
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}
	if number, err := api.CreateIssue(t.Context(), "Control", "Marker", 0, nil, nil); number != 7 || err != nil {
		t.Fatalf("CreateIssue = (%d, %v)", number, err)
	}
	if id, err := api.CreateComment(t.Context(), 7, "Duplicate"); id != 5000000012 || err != nil {
		t.Fatalf("CreateComment = (%d, %v)", id, err)
	}
	if err := api.ReopenIssue(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveBlockedByUsesOnlyTheRecordedBlockerID(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /repos/o/r/issues/9":
			reply(t, w, map[string]int64{"number": 9, "id": 5000000009})
		case "DELETE /repos/o/r/issues/7/dependencies/blocked_by/5000000009":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}
	if err := api.RemoveBlockedBy(t.Context(), 7, 9); err != nil {
		t.Fatal(err)
	}
}
