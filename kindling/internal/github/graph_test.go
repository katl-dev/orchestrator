package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
)

// graphQLServer answers GraphQL requests with answer and REST requests from
// rest, by path, and records every request.
func graphQLServer(t *testing.T, answer func(vars map[string]any) string, rest map[string]string) (*Client, *[]string) {
	t.Helper()
	var requested []string
	c := newTestClient(t, func(r *http.Request) *http.Response {
		if r.URL.Path != "/graphql" {
			requested = append(requested, r.Method+" "+r.URL.Path)
			body, ok := rest[r.URL.Path]
			if !ok {
				return jsonResponse(404, `{"message":"Not Found"}`, nil)
			}
			return jsonResponse(200, body, nil)
		}
		var req struct {
			Variables map[string]any `json:"variables"`
		}
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &req); err != nil {
			t.Fatal(err)
		}
		requested = append(requested, "graphql")
		return jsonResponse(200, `{"data":`+answer(req.Variables)+`}`, nil)
	})
	return c, &requested
}

const noComments = `{"pageInfo":{"hasNextPage":false},"nodes":[]}`

func observeAnswer(issueComments, prs string) string {
	return `{"repository":{
	  "issue":{"fullDatabaseId":"6754418578","number":7,"title":"T","body":"B","state":"OPEN",
	    "author":{"__typename":"User","login":"me"},"labels":{"nodes":[{"name":"kind/task"}]},
	    "issueDependenciesSummary":{"blockedBy":1},
	    "blockedBy":{"pageInfo":{"hasNextPage":false},"nodes":[
	      {"fullDatabaseId":"11","number":11,"title":"open one","state":"OPEN","author":{"__typename":"User","login":"me"},"labels":{"nodes":[{"name":"kind/design"}]},"issueDependenciesSummary":{"blockedBy":0}},
	      {"fullDatabaseId":"10","number":10,"title":"closed one","state":"CLOSED","author":{"__typename":"User","login":"me"},"labels":{"nodes":[]},"issueDependenciesSummary":{"blockedBy":0}}]},
	    "comments":` + issueComments + `},
	  "ref":{"target":{"oid":"abc"}},
	  "pullRequests":{"nodes":` + prs + `}}}`
}

func prNode(number int, owner, state, mergeable, comments string) string {
	return fmt.Sprintf(`{"number":%d,"id":"PR_%d","state":%q,"isDraft":true,"merged":%t,"mergedAt":null,
	  "headRefName":"kindling/issue-7","headRefOid":"h%d","url":"u","mergeable":%q,"mergeStateStatus":"DIRTY",
	  "headRepositoryOwner":{"login":%q},"labels":{"nodes":[]},"comments":%s}`,
		number, number, state, state == "MERGED", number, mergeable, owner, comments)
}

func TestObserveReadsAsREST(t *testing.T) {
	botComment := `{"pageInfo":{"hasNextPage":false},"nodes":[
	  {"fullDatabaseId":"4000000001","author":{"__typename":"Bot","login":"ci"},"body":"hi","url":"cu","createdAt":"2026-12-05T00:00:00Z"}]}`
	prComment := `{"pageInfo":{"hasNextPage":false},"nodes":[
	  {"fullDatabaseId":"5","author":{"__typename":"User","login":"me"},"body":"on 8","url":"pu","createdAt":"2026-12-05T00:00:00Z"}]}`
	prs := "[" + prNode(9, "someone-else", "OPEN", "MERGEABLE", noComments) + "," +
		prNode(8, "O", "OPEN", "CONFLICTING", prComment) + "," +
		prNode(5, "o", "MERGED", "UNKNOWN", noComments) + "]"
	var vars map[string]any
	c, _ := graphQLServer(t, func(v map[string]any) string { vars = v; return observeAnswer(botComment, prs) }, nil)

	o, err := c.Observe(context.Background(), 7, "kindling/issue-7")
	if err != nil {
		t.Fatal(err)
	}

	if vars["owner"] != "o" || vars["name"] != "r" || vars["branch"] != "kindling/issue-7" || vars["ref"] != "refs/heads/kindling/issue-7" {
		t.Errorf("variables = %v", vars)
	}
	if o.Issue.ID != 6754418578 || o.Issue.State != "open" || o.Issue.User.Login != "me" || !o.Issue.HasLabel("kind/task") || o.Issue.Dependencies.BlockedBy != 1 || o.Issue.Body != "B" {
		t.Errorf("issue = %+v", o.Issue)
	}
	if len(o.Comments) != 1 || o.Comments[0].User.Login != "ci[bot]" || o.Comments[0].ID != 4000000001 {
		t.Errorf("comments = %+v, want one by ci[bot] as REST names it", o.Comments)
	}
	if len(o.Blockers) != 1 || o.Blockers[0].Number != 11 || !o.Blockers[0].HasLabel("kind/design") {
		t.Errorf("blockers = %+v, want only the open #11", o.Blockers)
	}
	if o.BranchHead != "abc" {
		t.Errorf("branch head = %q", o.BranchHead)
	}
	// #9 is open too, but from a fork's branch of the same name.
	if o.PR == nil || o.PR.Number != 8 {
		t.Fatalf("pull request = %+v, want this repository's open #8", o.PR)
	}
	if o.PR.State != "open" || !o.PR.Draft || o.PR.Merged || !o.PR.Conflicts() || o.PR.Head.SHA != "h8" || o.PR.NodeID != "PR_8" {
		t.Errorf("pull request = %+v", o.PR)
	}
	if len(o.PRComments) != 1 || o.PRComments[0].Body != "on 8" {
		t.Errorf("pull request comments = %+v, want #8's", o.PRComments)
	}
}

func TestObserveMergedPullRequestIsClosedAndMerged(t *testing.T) {
	c, _ := graphQLServer(t, func(map[string]any) string {
		return observeAnswer(noComments, "["+prNode(5, "o", "MERGED", "UNKNOWN", noComments)+"]")
	}, nil)

	o, err := c.Observe(context.Background(), 7, "kindling/issue-7")
	if err != nil {
		t.Fatal(err)
	}

	if o.PR == nil || o.PR.State != "closed" || !o.PR.Merged || o.PR.Mergeable != nil {
		t.Errorf("pull request = %+v, want closed, merged, mergeability unknown", o.PR)
	}
}

// Comments past the page the query read hold the ledger as often as any, so
// they are read in full, not cut off.
func TestObserveReadsTruncatedCommentsOverREST(t *testing.T) {
	truncated := `{"pageInfo":{"hasNextPage":true},"nodes":[
	  {"fullDatabaseId":"1","author":{"__typename":"User","login":"me"},"body":"first","url":"u","createdAt":"2026-12-05T00:00:00Z"}]}`
	all := `[{"id":1,"user":{"login":"me"},"body":"first"},{"id":2,"user":{"login":"me"},"body":"ledger"}]`
	c, requested := graphQLServer(t, func(map[string]any) string { return observeAnswer(truncated, "[]") },
		map[string]string{"/repos/o/r/issues/7/comments": all})

	o, err := c.Observe(context.Background(), 7, "kindling/issue-7")
	if err != nil {
		t.Fatal(err)
	}

	if len(o.Comments) != 2 || o.Comments[1].Body != "ledger" {
		t.Errorf("comments = %+v, requested %q", o.Comments, *requested)
	}
}

func TestOpenIssueGraph(t *testing.T) {
	issue := func(n int, labels string, blockedBy int, blockers string) string {
		return fmt.Sprintf(`{"fullDatabaseId":"%d","number":%d,"title":"t","state":"OPEN","author":{"__typename":"User","login":"me"},
		  "labels":{"nodes":%s},"issueDependenciesSummary":{"blockedBy":%d},
		  "blockedBy":{"pageInfo":{"hasNextPage":false},"nodes":%s}}`, n, n, labels, blockedBy, blockers)
	}
	both := `[{"name":"a"},{"name":"b"}]`
	blocker := `[` + issue(30, `[]`, 0, `[]`) + `,{"fullDatabaseId":"31","number":31,"state":"CLOSED","labels":{"nodes":[]},"issueDependenciesSummary":{"blockedBy":0}}]`
	var cursors []any
	c, requested := graphQLServer(t, func(v map[string]any) string {
		cursors = append(cursors, v["after"])
		if v["after"] == nil {
			return `{"repository":{"issues":{"pageInfo":{"hasNextPage":true,"endCursor":"c1"},"nodes":[` +
				issue(3, both, 1, blocker) + `,` + issue(2, `[{"name":"a"}]`, 0, `[]`) + `]}}}`
		}
		return `{"repository":{"issues":{"pageInfo":{"hasNextPage":false},"nodes":[` + issue(1, both, 0, `[]`) + `]}}}`
	}, nil)

	issues, blockers, err := c.OpenIssueGraph(context.Background(), []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}

	var got []int
	for _, i := range issues {
		got = append(got, i.Number)
	}
	// #2 carries only one of the labels, which GraphQL's filter lets through.
	if fmt.Sprint(got) != "[3 1]" {
		t.Errorf("issues = %v, want [3 1]; requested %q with cursors %v", got, *requested, cursors)
	}
	if fmt.Sprint(cursors) != "[<nil> c1]" {
		t.Errorf("cursors = %v, want the second page after c1", cursors)
	}
	if len(blockers[3]) != 1 || blockers[3][0].Number != 30 {
		t.Errorf("blockers of #3 = %+v, want only the open #30", blockers[3])
	}
	if _, ok := blockers[1]; ok {
		t.Errorf("#1 has no blockers but has an entry")
	}
}

// derive reads a closed sub-issue's reason as GitHub spells it in REST, so a
// reason left upper-case would count a dropped sub-issue as completed.
func TestIssueGraphMapsSubIssueFields(t *testing.T) {
	var vars map[string]any
	c, _ := graphQLServer(t, func(v map[string]any) string {
		vars = v
		return `{"repository":{"issue":{"fullDatabaseId":"7","number":7,"title":"t","state":"CLOSED","stateReason":"NOT_PLANNED","issueType":{"name":"Epic"},
		  "subIssuesSummary":{"total":2},"parent":{"number":9},"author":{"__typename":"User","login":"me"},
		  "labels":{"nodes":[]},"issueDependenciesSummary":{"blockedBy":1},
		  "blockedBy":{"pageInfo":{"hasNextPage":false},"nodes":[
		    {"fullDatabaseId":"5","number":5,"title":"open","issueType":null,"state":"OPEN","parent":null,"labels":{"nodes":[]}},
		    {"fullDatabaseId":"4","number":4,"title":"done","state":"CLOSED","labels":{"nodes":[]}}]}}}}`
	}, nil)

	i, blockers, err := c.IssueGraph(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}

	if vars["n"] != float64(7) {
		t.Errorf("variables = %v", vars)
	}
	if i.StateReason != "not_planned" || i.SubIssues.Total != 2 || i.Parent != 9 {
		t.Errorf("issue = %+v, want reason not_planned, 2 sub-issues, parent 9", i)
	}
	if i.Type == nil || i.Type.Name != "Epic" || len(blockers) == 0 || blockers[0].Type != nil {
		t.Errorf("types = %+v, blockers %+v, want Epic and none", i.Type, blockers)
	}
	if len(blockers) != 1 || blockers[0].Number != 5 || blockers[0].Parent != 0 {
		t.Errorf("blockers = %+v, want only the open #5", blockers)
	}
}
