package github

import (
	"context"
	"net/http"
	"testing"
)

// restServer answers REST requests from answers, keyed by path and query, and
// records every request so a test can see what was read.
func restServer(t *testing.T, answers map[string]string) (*Client, *[]string) {
	t.Helper()
	var requested []string
	c := newTestClient(t, func(r *http.Request) *http.Response {
		key := r.URL.Path
		if r.URL.RawQuery != "" {
			key += "?" + r.URL.RawQuery
		}
		requested = append(requested, key)
		body, ok := answers[key]
		if !ok {
			return jsonResponse(404, `{"message":"Not Found"}`, nil)
		}
		return jsonResponse(200, body, nil)
	})
	return c, &requested
}

const (
	observedIssue = `{"id":6754418578,"number":7,"title":"T","body":"B","state":"open","user":{"login":"me"},
	  "labels":[{"name":"kind/task"}],"issue_dependencies_summary":{"blocked_by":1},
	  "parent_issue_url":"https://api.github.com/repos/o/r/issues/3"}`
	observedBlockers = `[{"id":11,"number":11,"state":"open","labels":[{"name":"kind/design"}]},{"id":10,"number":10,"state":"closed"}]`
	branchPulls      = "/repos/o/r/pulls?state=all&per_page=100&head=o:kindling/issue-7"
)

func TestObserve(t *testing.T) {
	c, requested := restServer(t, map[string]string{
		"/repos/o/r/issues/7": observedIssue,
		"/repos/o/r/issues/7/dependencies/blocked_by?per_page=100": observedBlockers,
		"/repos/o/r/git/ref/heads/kindling/issue-7":                `{"object":{"sha":"abc"}}`,
		branchPulls:          `[{"number":5,"state":"closed","merged_at":"2026-12-01T00:00:00Z"},{"number":8,"state":"open","head":{"ref":"kindling/issue-7","sha":"h8"}}]`,
		"/repos/o/r/pulls/8": `{"number":8,"state":"open","draft":true,"node_id":"PR_8","head":{"ref":"kindling/issue-7","sha":"h8"},"mergeable":false,"mergeable_state":"dirty"}`,
		"/repos/o/r/issues/8/comments?per_page=100": `[{"id":4000000001,"user":{"login":"ci[bot]"},"body":"on 8"}]`,
	})

	o, err := c.Observe(context.Background(), 7, "kindling/issue-7")
	if err != nil {
		t.Fatalf("%v; requested %q", err, *requested)
	}

	if o.Issue.ID != 6754418578 || o.Issue.Body != "B" || !o.Issue.HasLabel("kind/task") || o.Issue.Parent != 3 {
		t.Errorf("issue = %+v, want #7 with its parent #3", o.Issue)
	}
	if len(o.Blockers) != 1 || o.Blockers[0].Number != 11 || !o.Blockers[0].HasLabel("kind/design") {
		t.Errorf("blockers = %+v, want only the open #11", o.Blockers)
	}
	if o.BranchHead != "abc" {
		t.Errorf("branch head = %q", o.BranchHead)
	}
	// The open pull request is chosen, and read alone for its mergeability,
	// which the list leaves out.
	if o.PR == nil || o.PR.Number != 8 || !o.PR.Draft || !o.PR.Conflicts() || o.PR.NodeID != "PR_8" {
		t.Fatalf("pull request = %+v, want #8, conflicting", o.PR)
	}
	if len(o.PRComments) != 1 || o.PRComments[0].Body != "on 8" || o.PRComments[0].User.Login != "ci[bot]" {
		t.Errorf("pull request comments = %+v, want #8's", o.PRComments)
	}
}

func TestObserveWithoutBranchOrBlockers(t *testing.T) {
	c, requested := restServer(t, map[string]string{
		"/repos/o/r/issues/7": `{"id":7,"number":7,"state":"open","issue_dependencies_summary":{"blocked_by":0}}`,
		branchPulls:           `[]`,
	})

	o, err := c.Observe(context.Background(), 7, "kindling/issue-7")
	if err != nil {
		t.Fatalf("%v; requested %q", err, *requested)
	}

	if o.BranchHead != "" || o.PR != nil || o.Blockers != nil {
		t.Errorf("observation = %+v, want no branch, pull request or blockers", o)
	}
}

func TestObserveMergedPullRequestIsClosedAndMerged(t *testing.T) {
	c, requested := restServer(t, map[string]string{
		"/repos/o/r/issues/7": `{"id":7,"number":7,"state":"open"}`,
		branchPulls:           `[{"number":5,"state":"closed","merged_at":"2026-12-01T00:00:00Z"}]`,
		"/repos/o/r/issues/5/comments?per_page=100": `[]`,
	})

	o, err := c.Observe(context.Background(), 7, "kindling/issue-7")
	if err != nil {
		t.Fatalf("%v; requested %q", err, *requested)
	}

	if o.PR == nil || o.PR.State != "closed" || !o.PR.Merged || o.PR.Mergeable != nil {
		t.Errorf("pull request = %+v, want closed, merged, mergeability unknown", o.PR)
	}
}
