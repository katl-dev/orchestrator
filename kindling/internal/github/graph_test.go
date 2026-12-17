package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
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

// Reject treating all GraphQL errors as a successful partial read.
func TestOpenIssueGraphIgnoresOnlyForbiddenFieldValues(t *testing.T) {
	const forbidden = `{"type":"FORBIDDEN","message":"cannot read fields","path":["repository","issues","nodes",0,"issueFieldValues"]}`
	for _, tc := range []struct {
		name   string
		errors string
		wantOK bool
	}{
		{"field forbidden", forbidden, true},
		{"mixed paths", forbidden + `,{"type":"FORBIDDEN","message":"cannot read labels","path":["repository","issues","nodes",0,"labels"]}`, false},
		{"other error on field", strings.Replace(forbidden, "FORBIDDEN", "INTERNAL", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, func(r *http.Request) *http.Response {
				return jsonResponse(200, `{"data":{"repository":{"issues":{"nodes":[
					{"fullDatabaseId":"1000","number":1,"state":"OPEN","issueFieldValues":null,"labels":{"nodes":[{"name":"priority/p1"}]}}
				]}}},"errors":[`+tc.errors+`]}`, nil)
			})
			issues, _, err := c.OpenIssueGraph(context.Background(), nil)
			if !tc.wantOK {
				if err == nil {
					t.Fatal("partial GraphQL failure was ignored")
				}
				return
			}
			if err != nil || len(issues) != 1 || !issues[0].HasLabel("priority/p1") {
				t.Errorf("expected the decoded issue and its label, got %v, %v", issues, err)
			}
		})
	}
}

func TestOpenIssueGraph(t *testing.T) {
	issue := func(n int, labels string, blockedBy int, blockers string) string {
		return fmt.Sprintf(`{"fullDatabaseId":"%d","number":%d,"title":"t%d","state":"OPEN","author":{"__typename":"User","login":"me"},
		  "labels":{"nodes":%s},"issueDependenciesSummary":{"blockedBy":%d},
		  "blockedBy":{"pageInfo":{"hasNextPage":false},"nodes":%s}}`, n, n, n, labels, blockedBy, blockers)
	}
	ref := func(n int, state, repo string) string {
		return fmt.Sprintf(`{"fullDatabaseId":"%d","number":%d,"state":%q,"repository":{"nameWithOwner":%q}}`, n, n, state, repo)
	}
	both := `[{"name":"a"},{"name":"b"}]`
	// #3 is blocked by #30, listed on the next page; by #31, closed; and by
	// #5 of another repository, which shares no number with anything listed.
	blockers3 := `[` + ref(30, "OPEN", "o/r") + `,` + ref(31, "CLOSED", "o/r") + `,` + ref(905, "OPEN", "other/repo") + `]`
	var cursors []any
	c, requested := graphQLServer(t, func(v map[string]any) string {
		cursors = append(cursors, v["after"])
		if v["after"] == nil {
			return `{"repository":{"issues":{"pageInfo":{"hasNextPage":true,"endCursor":"c1"},"nodes":[` +
				issue(3, both, 3, blockers3) + `,` + issue(2, `[{"name":"a"}]`, 0, `[]`) + `]}}}`
		}
		return `{"repository":{"issues":{"pageInfo":{"hasNextPage":false},"nodes":[` +
			issue(1, both, 0, `[]`) + `,` + issue(30, `[{"name":"kind/design"}]`, 0, `[]`) + `]}}}`
	}, map[string]string{
		"/repos/other/repo/issues/905": `{"id":905,"number":905,"title":"elsewhere","state":"open","labels":[{"name":"x"}]}`,
	})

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
	var numbers []int
	for _, b := range blockers[3] {
		numbers = append(numbers, b.Number)
	}
	if fmt.Sprint(numbers) != "[30 905]" {
		t.Fatalf("blockers of #3 = %v, want the open #30 and #905", numbers)
	}
	// The query reads a blocker's identity only, so its fields must come from
	// the listing or from REST.
	if b := blockers[3][0]; b.Title != "t30" || !b.HasLabel("kind/design") {
		t.Errorf("listed blocker = %+v, want #30 as the listing read it", b)
	}
	if b := blockers[3][1]; b.Title != "elsewhere" || !b.HasLabel("x") {
		t.Errorf("unlisted blocker = %+v, want #905 as REST read it", b)
	}
	if _, ok := blockers[1]; ok {
		t.Errorf("#1 has no blockers but has an entry")
	}
}

// GitHub charges a query by the items it could return, so a blocker's own
// connections are charged once per possible blocker of every listed issue.
func TestOpenIssueGraphReadsNoBlockerConnections(t *testing.T) {
	_, blockedBy, ok := strings.Cut(openIssueGraphQuery, "blockedBy(")
	if !ok {
		t.Fatal("the query reads no blockers")
	}
	if strings.Contains(blockedBy, "(first:") {
		t.Errorf("the query reads a connection of each blocker: %s", blockedBy)
	}
}

// A missing issue reported through GraphQL must be distinguishable from a
// retryable failure to read its graph.
func TestIssueGraphRecognizesMissingIssue(t *testing.T) {
	c := newTestClient(t, func(r *http.Request) *http.Response {
		return jsonResponse(200, `{"data":{"repository":{"issue":null}},"errors":[
		  {"type":"NOT_FOUND","path":["repository","issue"],"message":"Could not resolve to an Issue with the number of 9."}
		]}`, nil)
	})
	if _, _, err := c.IssueGraph(context.Background(), 9); !IsNotFound(err) {
		t.Fatalf("IssueGraph error = %v, want not found", err)
	}
}

// derive reads a closed sub-issue's reason as GitHub spells it in REST, so a
// reason left upper-case would count a dropped sub-issue as completed.
func TestIssueGraphMapsSubIssueFields(t *testing.T) {
	var vars map[string]any
	c, _ := graphQLServer(t, func(v map[string]any) string {
		vars = v
		return `{"repository":{"issue":{"fullDatabaseId":"7","number":7,"title":"t","state":"CLOSED","stateReason":"NOT_PLANNED","issueType":{"name":"Epic"},
		  "subIssuesSummary":{"total":2},"parent":{"number":9,"repository":{"nameWithOwner":"o/r"}},"author":{"__typename":"User","login":"me"},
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
