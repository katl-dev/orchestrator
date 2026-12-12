package github

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Lookup of the latest PR needs closed and merged rows as well as open rows,
// even when the first page has only open ones.
func TestBranchPullRequestsReadsAllStatesAndPages(t *testing.T) {
	api := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		if req.Variables.Branch != "seter/issue-7" || !strings.Contains(req.Query, "headRefName: $branch, states: [OPEN, CLOSED, MERGED]") {
			t.Errorf("branch lookup = %q, %s", req.Variables.Branch, req.Query)
		}
		if req.Variables.After == nil {
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{
				"nodes":[{"number":41,"state":"OPEN","headRefOid":"one"}],
				"pageInfo":{"hasNextPage":true,"endCursor":"cursor"}
			}}}}`))
			return
		}
		if *req.Variables.After != "cursor" {
			t.Errorf("next cursor = %q", *req.Variables.After)
		}
		_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequests":{
			"nodes":[{"number":42,"state":"MERGED","headRefOid":"two","merged":true}],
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
