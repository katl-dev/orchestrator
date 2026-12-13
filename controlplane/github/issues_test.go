package github

import (
	"encoding/json"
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
func TestBranchPullRequestsReadsAllStatesAndPages(t *testing.T) {
	api := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		if req.Variables.Branch != "seter/issue-7" ||
			!strings.Contains(req.Query, "headRefName: $branch, states: [OPEN, CLOSED, MERGED]") ||
			!strings.Contains(req.Query, "isCrossRepository") {
			t.Errorf("branch lookup = %q, %s", req.Variables.Branch, req.Query)
		}
		if req.Variables.After == nil {
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{
				"nodes":[{"number":41,"state":"OPEN","headRefOid":"one","isCrossRepository":false},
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
	if err != nil || len(prs) != 2 || prs[0].Number != 41 || prs[1].Number != 42 || !prs[1].Merged || prs[1].HeadOID != "two" {
		t.Fatalf("BranchPullRequests = (%+v, %v)", prs, err)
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
	if number, err := api.CreateIssue(t.Context(), "Control", "Marker", nil); number != 7 || err != nil {
		t.Fatalf("CreateIssue = (%d, %v)", number, err)
	}
	if id, err := api.CreateComment(t.Context(), 7, "Duplicate"); id != 5000000012 || err != nil {
		t.Fatalf("CreateComment = (%d, %v)", id, err)
	}
	if err := api.ReopenIssue(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
}
