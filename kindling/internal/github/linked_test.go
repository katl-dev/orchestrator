package github

import (
	"context"
	"slices"
	"testing"
)

// Each connection can run out of pages independently. A single cursor for
// all three, or stopping when any connection ends, drops direct evidence.
func TestLinkedWorkReadsEachConnectionToTheEnd(t *testing.T) {
	c, _ := graphQLServer(t, func(vars map[string]any) string {
		if vars["userLinkedOnly"] != true {
			t.Fatalf("linked-work filter = %v", vars["userLinkedOnly"])
		}
		switch vars["commentAfter"] {
		case nil:
			return `{"repository":{"issue":{
			  "author":{"login":"me"},
			  "bodyHTML":"<a href=\"/o/r/issues/1\">#1</a><code>#999</code>",
			  "comments":{"pageInfo":{"hasNextPage":true,"endCursor":"cm1"},"nodes":[]},
			  "timelineItems":{"pageInfo":{"hasNextPage":true,"endCursor":"tl1"},"nodes":[]},
			  "closedByPullRequestsReferences":{"pageInfo":{"hasNextPage":true,"endCursor":"pr1"},"nodes":[]}
			}}}`
		case "cm1":
			if vars["timelineAfter"] != "tl1" || vars["prAfter"] != "pr1" {
				t.Fatalf("connection cursors = %v", vars)
			}
			return `{"repository":{"issue":{
			  "comments":{"nodes":[{"author":{"login":"me"},"bodyHTML":"<a href=\"https://github.com/another/repo/pull/2\">another/repo#2</a>"},
			                       {"author":{"login":"stranger"},"bodyHTML":"<a href=\"/o/r/issues/5\">#5</a>"}]},
			  "timelineItems":{"nodes":[{"source":{"number":3,"repository":{"nameWithOwner":"O/R"}}}]},
			  "closedByPullRequestsReferences":{"pageInfo":{"hasNextPage":true,"endCursor":"pr2"},"nodes":[]}
			}}}`
		default:
			if vars["prAfter"] != "pr2" || vars["comments"] != false || vars["timeline"] != false {
				t.Fatalf("continued connections = %v", vars)
			}
			return `{"repository":{"issue":{
			  "closedByPullRequestsReferences":{"nodes":[{"number":4,"repository":{"nameWithOwner":"o/r"}}]}
			}}}`
		}
	}, nil)

	got, err := c.LinkedWork(context.Background(), 7,
		func(login string) bool { return login == "me" },
		func(c Comment) bool { return c.User.Login == "me" },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Outgoing, []WorkRef{{"o/r", 1}, {"another/repo", 2}}) ||
		!slices.Equal(got.Backlinks, []WorkRef{{"o/r", 3}}) ||
		!slices.Equal(got.PullRequests, []WorkRef{{"o/r", 4}}) {
		t.Fatalf("direct references = %+v", got)
	}
}

// A maintainer's PR can close an issue through a closing keyword. Reject
// filtering out those references or dropping a later page of them.
func TestClosingPullRequests(t *testing.T) {
	c, _ := graphQLServer(t, func(vars map[string]any) string {
		if vars["userLinkedOnly"] != false || vars["comments"] != false || vars["timeline"] != false || vars["prs"] != true {
			t.Fatalf("closing-reference query = %v", vars)
		}
		if vars["prAfter"] == nil {
			return `{"repository":{"issue":{"closedByPullRequestsReferences":{"pageInfo":{"hasNextPage":true,"endCursor":"pr1"},"nodes":[{"number":1,"repository":{"nameWithOwner":"o/r"}}]}}}}`
		}
		if vars["prAfter"] != "pr1" {
			t.Fatalf("closing-reference cursor = %v", vars["prAfter"])
		}
		return `{"repository":{"issue":{"closedByPullRequestsReferences":{"nodes":[{"number":2,"repository":{"nameWithOwner":"o/r"}}]}}}}`
	}, nil)
	got, err := c.ClosingPullRequests(context.Background(), 7)
	if err != nil || !slices.Equal(got, []WorkRef{{"o/r", 1}, {"o/r", 2}}) {
		t.Fatalf("ClosingPullRequests = %+v, %v", got, err)
	}
}
