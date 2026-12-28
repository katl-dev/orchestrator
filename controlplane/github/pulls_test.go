package github

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestPullRequestWrites(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		want := map[string]string{"title": "Fix parser", "body": "Summary"}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls":
			want["base"], want["head"] = "trunk", "seter/issue-7"
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/o/r/pulls/42":
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || !maps.Equal(payload, want) {
			t.Errorf("payload = %v, want %v (error %v)", payload, want, err)
		}
		reply(t, w, map[string]int{"id": 1001, "number": 42})
	}
	number, err := api.CreatePullRequest(t.Context(), "trunk", "seter/issue-7", "Fix parser", "Summary")
	if err != nil || number != 42 {
		t.Fatalf("CreatePullRequest = %d, %v", number, err)
	}
	if err := api.EditPullRequest(t.Context(), int(number), "Fix parser", "Summary"); err != nil {
		t.Fatal(err)
	}
}

func TestPullRequestDisposalTargets(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls":
			if r.URL.Query().Get("base") != "seter/issue-7" || r.URL.Query().Get("state") != "open" {
				t.Errorf("stack lookup query = %s", r.URL.RawQuery)
			}
			reply(t, w, []map[string]int{{"number": 63}})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/o/r/pulls/42":
			var payload map[string]string
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || !maps.Equal(payload, map[string]string{"state": "closed"}) {
				t.Errorf("close payload = %v, error = %v", payload, err)
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}
	got, err := api.OpenPullRequestsBasedOn(t.Context(), "seter/issue-7")
	if err != nil || !slices.Equal(got, []int{63}) {
		t.Fatalf("stack = %v, error = %v", got, err)
	}
	if err := api.ClosePullRequest(t.Context(), 42); err != nil {
		t.Fatal(err)
	}
}

func TestCreatePullRequestClassifiesDuplicateAsLanded(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		reply(t, w, map[string]any{
			"message": "Validation Failed",
			"errors":  []map[string]string{{"message": "A pull request already exists for o:seter/issue-7."}},
		})
	}
	_, err := api.CreatePullRequest(t.Context(), "trunk", "seter/issue-7", "Fix parser", "Summary")
	if got := ClassifyCreate(err); got != Landed {
		t.Fatalf("ClassifyCreate(%v) = %v, want Landed", err, got)
	}
}

func TestDefaultBranchReadsRepository(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	branches := []string{"trunk", "main"}
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		reply(t, w, map[string]string{"default_branch": branches[0]})
		branches = branches[1:]
	}
	for _, want := range branches {
		branch, err := api.DefaultBranch(t.Context())
		if err != nil || branch != want {
			t.Fatalf("DefaultBranch = %q, %v, want %q", branch, err, want)
		}
	}
}

// A merge outside the requested window and to another base still bounds
// attribution. An unrelated or fork branch must not bound the work branch.
func TestMergeHistoryIncludesPriorWorkBranchMerges(t *testing.T) {
	api := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		if !strings.Contains(req.Query, "states: [MERGED]") || !strings.Contains(req.Query, "mergeCommit { oid }") {
			t.Errorf("history query = %s", req.Query)
		}
		if req.Variables.After == nil {
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{
				"nodes":[
					{"number":10,"baseRefName":"release","headRefName":"seter/issue-7","merged":true,"mergedAt":"2025-01-01T00:00:00Z","mergeCommit":{"oid":"old"}},
					{"number":11,"baseRefName":"main","headRefName":"unrelated","merged":true,"mergedAt":"2025-01-01T00:00:00Z","mergeCommit":{"oid":"unrelated"}},
					{"number":12,"baseRefName":"main","headRefName":"seter/issue-7","merged":true,"mergedAt":"2025-01-01T00:00:00Z","isCrossRepository":true,"mergeCommit":{"oid":"fork"}}],
				"pageInfo":{"hasNextPage":true,"endCursor":"next"}
			}}}}`))
			return
		}
		if *req.Variables.After != "next" {
			t.Errorf("unexpected cursor %q", *req.Variables.After)
		}
		_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{
			"nodes":[{"number":20,"baseRefName":"main","headRefName":"seter/issue-7","merged":true,"mergedAt":"2025-06-01T00:00:00Z","mergeCommit":{"oid":"requested"}}],
			"pageInfo":{"hasNextPage":false}
		}}}}`))
	})
	got, err := api.MergeHistory(t.Context(), "main", []string{"requested", "direct"})
	if err != nil || len(got) != 2 || got[0].Number != 10 || got[0].MergeOID != "old" || got[1].Number != 20 || got[1].MergeOID != "requested" {
		t.Fatalf("MergeHistory = %+v, %v", got, err)
	}
}
