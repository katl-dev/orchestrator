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
	branchRefs       = "/repos/o/r/git/matching-refs/heads/kindling/issue-7"
	branchPulls      = "/repos/o/r/pulls?state=all&per_page=100&head=o:kindling/issue-7"
)

func TestObserve(t *testing.T) {
	c, requested := restServer(t, map[string]string{
		"/repos/o/r/issues/7": observedIssue,
		"/repos/o/r/issues/7/dependencies/blocked_by?per_page=100": observedBlockers,
		branchRefs:           `[{"ref":"refs/heads/kindling/issue-7","object":{"sha":"abc"}}]`,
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
		branchRefs:            `[]`,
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

// Reject a branch read that spends a request on every observation of an
// issue without a branch because its earlier response could not be cached.
func TestObserveBranchlessIssueUsesConditionalRead(t *testing.T) {
	const etag = `"empty-refs"`
	reads := 0
	c := newTestClient(t, func(r *http.Request) *http.Response {
		switch r.URL.RequestURI() {
		case "/repos/o/r/issues/7":
			return jsonResponse(http.StatusOK, `{"number":7,"state":"open"}`, nil)
		case branchPulls:
			return jsonResponse(http.StatusOK, `[]`, nil)
		case branchRefs:
			reads++
			want := ""
			if reads == 2 {
				want = etag
			}
			if got := r.Header.Get("If-None-Match"); got != want {
				t.Errorf("branch read %d sent If-None-Match %q, want %q", reads, got, want)
			}
			if reads == 2 {
				return jsonResponse(http.StatusNotModified, "", nil)
			}
			header := http.Header{}
			header.Set("ETag", etag)
			return jsonResponse(http.StatusOK, `[]`, header)
		default:
			t.Errorf("unexpected request %s", r.URL.RequestURI())
			return jsonResponse(http.StatusNotFound, `{}`, nil)
		}
	})

	for n := 1; n <= 2; n++ {
		o, err := c.Observe(t.Context(), 7, "kindling/issue-7")
		if err != nil || o.BranchHead != "" {
			t.Fatalf("observation %d has head %q and error %v, want no head and no error", n, o.BranchHead, err)
		}
	}
	if reads != 2 {
		t.Errorf("branch reads = %d, want 2", reads)
	}
}

// Reject mistaking the first prefix match for the issue branch.
func TestObserveUsesExactBranchRef(t *testing.T) {
	const longer = `{"ref":"refs/heads/kindling/issue-70","object":{"sha":"h70"}}`
	const exact = `{"ref":"refs/heads/kindling/issue-7","object":{"sha":"h7"}}`
	for _, tc := range []struct {
		name, refs, head string
	}{
		{"longer issue number only", "[" + longer + "]", ""},
		{"exact ref after longer issue number", "[" + longer + "," + exact + "]", "h7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, requested := restServer(t, map[string]string{
				"/repos/o/r/issues/7": `{"number":7,"state":"open"}`,
				branchRefs:            tc.refs,
				branchPulls:           `[]`,
			})
			o, err := c.Observe(t.Context(), 7, "kindling/issue-7")
			if err != nil || o.BranchHead != tc.head {
				t.Errorf("head = %q, error = %v, want head %q and no error; requested %q", o.BranchHead, err, tc.head, *requested)
			}
		})
	}
}

// Reject treating a failure to read the references as an absent branch.
func TestObserveReportsMissingRefListing(t *testing.T) {
	c, _ := restServer(t, map[string]string{
		"/repos/o/r/issues/7": `{"number":7,"state":"open"}`,
		branchPulls:           `[]`,
	})
	if _, err := c.Observe(t.Context(), 7, "kindling/issue-7"); !IsNotFound(err) {
		t.Errorf("Observe returned %v, want the ref listing's 404", err)
	}
}

func TestObserveMergedPullRequestIsClosedAndMerged(t *testing.T) {
	c, requested := restServer(t, map[string]string{
		"/repos/o/r/issues/7": `{"id":7,"number":7,"state":"open"}`,
		branchRefs:            `[]`,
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
