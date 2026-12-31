package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
)

type graphTransport func(*http.Request) (*http.Response, error)

func (f graphTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Pagination, state changes, and repository membership must survive the
// GitHub read and produce the same report as the offline facts.
func TestIssueGraphGitHub(t *testing.T) {
	var snapshot issues.GraphSnapshot
	if err := readJSON("../../issues/testdata/graph.json", &snapshot); err != nil {
		t.Fatal(err)
	}
	for i := range snapshot.Issues {
		issue := &snapshot.Issues[i]
		switch issue.Number {
		case 7:
			issue.Blockers = []int{6}
		case 8:
			issue.Blockers = []int{10, 14}
		case 11:
			issue.Closed = true
			issue.Events = append(issue.Events, issues.GraphStateEvent{At: snapshot.At.Add(time.Hour), Closed: true})
		case 14:
			issue.Blockers = []int{8}
		}
	}
	for _, issue := range []issues.GraphIssue{
		{Number: 16, Title: "External links", Body: "Closes when: Other/Repo#202 merges and Other/Repo#203 closes."},
		{Number: 17, Title: "Missing reference", Body: "Closes when: #102 closes."},
		{Number: 18, Title: "References outside the GraphQL Int range", Body: "Closes when: #100 merges, #2147483648 closes, and Other/Missing#2147483648 closes."},
	} {
		issue.CreatedAt = snapshot.Issues[0].CreatedAt
		issue.Labels = []string{"design"}
		snapshot.Issues = append(snapshot.Issues, issue)
	}
	snapshot.References = append(snapshot.References,
		issues.GraphReference{Repository: "other/repo", Number: 202, Resolved: true},
		issues.GraphReference{Repository: "other/repo", Number: 203, Resolved: true},
		issues.GraphReference{Repository: snapshot.Repository, Number: 102},
	)
	path := filepath.Join(t.TempDir(), "graph.json")
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	offline := graphTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("offline report made a GitHub request")
		return nil, nil
	})
	args := []string{"--target", "testdata/target.toml", "--days", "3"}
	var fileReport, githubReport, stderr bytes.Buffer
	if code := runIssueGraph(t.Context(), append(args, "--snapshot", path), &fileReport, &stderr, offline, nil); code != 0 {
		t.Fatalf("offline exit %d: %s", code, &stderr)
	}
	t.Setenv("GH_TOKEN", "caller-token")
	t.Setenv("SETER_TOKEN", "gateway-token")
	respond := fakeGraphGitHub(t, snapshot)
	capturedAt := false
	transport := graphTransport(func(req *http.Request) (*http.Response, error) {
		if !capturedAt {
			t.Fatal("GitHub read started before the snapshot time was captured")
		}
		return respond(req)
	})
	if code := runIssueGraph(t.Context(), append(args, "--repo", "KATL-DEV/OldName"), &githubReport, &stderr, transport, func() time.Time {
		capturedAt = true
		return snapshot.At
	}); code != 0 {
		t.Fatalf("GitHub exit %d: %s", code, &stderr)
	}
	if !bytes.Equal(githubReport.Bytes(), fileReport.Bytes()) {
		t.Fatalf("GitHub report: %s\nfile report: %s", &githubReport, &fileReport)
	}
	var report issues.GraphReport
	if err := json.Unmarshal(githubReport.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Cycles) != 1 || !slices.Equal(report.Cycles[0].Members, []int{8, 14}) {
		t.Fatalf("cycles = %+v, want only #8 and #14", report.Cycles)
	}
	if len(report.Finished) != 1 || report.Finished[0].Number != 1 || len(report.Stalled) != 1 || report.Stalled[0].Number != 3 {
		t.Fatalf("finished = %+v, stalled = %+v, want finished #1 and stalled #3", report.Finished, report.Stalled)
	}
	if len(report.ConditionsMet) != 2 || report.ConditionsMet[0].Number != 5 || report.ConditionsMet[1].Number != 16 {
		t.Fatalf("conditions met = %+v, want #5 and #16", report.ConditionsMet)
	}
	if len(report.Days) != 3 || report.Days[2].Date != "2026-01-15" || report.Days[2].Open != 14 || report.Days[2].Closed != 0 {
		t.Fatalf("days = %+v, want the second-page reopen and no close on January 15", report.Days)
	}
}

func TestIssueGraphRequiresOneSource(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--repo", ""},
		{"--repo", "katl-dev/katl", "--snapshot", "graph.json"},
		{"--repo", "katl-dev/katl", "--snapshot", ""},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"issue", "graph"}, args...), nil, &stdout, &stderr); code != 2 || stdout.Len() != 0 {
			t.Errorf("args %q: exit %d, stdout %q, stderr %q, want exit 2 with no report", args, code, &stdout, &stderr)
		}
	}
}

type graphFields = map[string]any

func fakeGraphGitHub(t *testing.T, snapshot issues.GraphSnapshot) graphTransport {
	t.Helper()
	nodes := make(map[int]issues.GraphIssue)
	var first, second []graphFields
	for i, issue := range snapshot.Issues {
		nodes[issue.Number] = issue
		if i < 5 {
			first = append(first, graphIssueNode(issue))
		} else {
			second = append(second, graphIssueNode(issue))
		}
	}
	return func(req *http.Request) (*http.Response, error) {
		if got := req.Header.Get("Authorization"); got != "token caller-token" {
			t.Fatalf("unexpected Authorization header %q", got)
		}
		if req.Method != http.MethodPost || req.URL.String() != "https://api.github.com/graphql" {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		defer func() { _ = req.Body.Close() }()
		var request struct {
			Query     string
			Variables json.RawMessage
		}
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		var vars struct {
			Owner, Name, After string
			Number             int
		}
		if err := json.Unmarshal(request.Variables, &vars); err != nil {
			t.Fatal(err)
		}
		operation := strings.Fields(request.Query)
		if len(operation) < 2 || operation[0] != "query" || strings.Contains(request.Query, "mutation") {
			t.Fatalf("expected a read-only query, got %q", request.Query)
		}
		repo := vars.Owner + "/" + vars.Name
		after := vars.After
		var fields graphFields
		var problems []graphFields
		issue := nodes[vars.Number]
		switch name, _, _ := strings.Cut(operation[1], "("); name {
		case "GraphIssues":
			if repo != "KATL-DEV/OldName" && repo != snapshot.Repository {
				t.Fatalf("unexpected repository %q", repo)
			}
			fields = graphFields{"nameWithOwner": snapshot.Repository}
			switch after {
			case "":
				fields["issues"] = graphPage(first, "issues-next")
			case "issues-next":
				fields["issues"] = graphPage(second, "")
			default:
				t.Fatalf("unexpected issue page cursor %q", after)
			}
		case "GraphEvents":
			if vars.Number != 11 || after != "events-next" {
				t.Fatalf("unexpected timeline page #%d at %q", vars.Number, after)
			}
			fields = graphIssuePage(graphPage([]graphFields{graphEvent(issue.Events[1]), graphEvent(issue.Events[2])}, ""))
		case "GraphBlockers":
			if vars.Number != 8 || after != "blockers-next" {
				t.Fatalf("unexpected blocker page #%d at %q", vars.Number, after)
			}
			fields = graphIssuePage(graphPage([]graphFields{graphBlocker(14, "KATL-Dev/KATL")}, ""))
		case "GraphSubIssues":
			var children []graphFields
			for _, child := range issue.SubIssues {
				children = append(children, graphChild(child, issue.CreatedAt))
			}
			switch {
			case len(children) == 0:
				t.Fatalf("unexpected sub-issue query for #%d", vars.Number)
			case after == "children-next" && len(children) > 1:
				children[1]["repository"] = graphFields{"nameWithOwner": "other/repo"}
				fields = graphIssuePage(graphPage(children[1:], ""))
			case after == "" && len(children) > 1:
				fields = graphIssuePage(graphPage(children[:1], "children-next"))
			case after == "":
				fields = graphIssuePage(graphPage(children, ""))
			default:
				t.Fatalf("unexpected sub-issue page #%d at %q", vars.Number, after)
			}
		case "GraphReferences":
			if !strings.Contains(request.Query, "issueState: state") || !strings.Contains(request.Query, "pullState: state") {
				t.Fatalf("reference query needs distinct issue and pull request state aliases: %s", request.Query)
			}
			switch repo {
			case snapshot.Repository:
				fields = graphFields{"n100": graphFields{"pullState": "MERGED"}, "n101": graphFields{"pullState": "CLOSED"}, "n102": nil}
				problems = []graphFields{{"type": "NOT_FOUND", "message": "missing #102", "path": []string{"repository", "n102"}}}
			case "other/repo":
				fields = graphFields{"n202": graphFields{"pullState": "MERGED"}, "n203": graphFields{"issueState": "CLOSED"}}
			default:
				t.Fatalf("unexpected reference repository %q", repo)
			}
			var variables map[string]json.RawMessage
			if err := json.Unmarshal(request.Variables, &variables); err != nil {
				t.Fatal(err)
			}
			if len(variables) != len(fields)+2 {
				t.Fatalf("unexpected reference variables %s", request.Variables)
			}
			for alias := range fields {
				if string(variables[alias]) != alias[1:] || !strings.Contains(request.Query, alias+": issueOrPullRequest(number: $"+alias+")") {
					t.Fatalf("missing query for %s with variables %s", alias, request.Variables)
				}
			}
		default:
			t.Fatalf("unexpected query %q", request.Query)
		}
		data, err := json.Marshal(graphFields{"data": graphFields{"repository": fields}, "errors": problems})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
	}
}

func graphPage(nodes []graphFields, next string) graphFields {
	return graphFields{"nodes": nodes, "pageInfo": graphFields{"hasNextPage": next != "", "endCursor": next}}
}

func graphIssuePage(page graphFields) graphFields {
	return graphFields{"issue": graphFields{"page": page}}
}

func graphState(closed bool) string {
	if closed {
		return "CLOSED"
	}
	return "OPEN"
}

func graphIssueNode(issue issues.GraphIssue) graphFields {
	var labels, events, blockers []graphFields
	for _, label := range issue.Labels {
		labels = append(labels, graphFields{"name": label})
	}
	for _, event := range issue.Events {
		events = append(events, graphEvent(event))
	}
	for _, number := range issue.Blockers {
		blockers = append(blockers, graphBlocker(number, "katl-dev/katl"))
	}
	timeline := graphPage(events, "")
	blockedBy := graphPage(blockers, "")
	switch issue.Number {
	case 6:
		blockedBy = graphPage([]graphFields{graphBlocker(7, "other/repo")}, "")
	case 8:
		blockedBy = graphPage(blockers[:1], "blockers-next")
	case 11:
		timeline = graphPage(events[:1], "events-next")
	}
	return graphFields{
		"number":           issue.Number,
		"title":            issue.Title,
		"body":             issue.Body,
		"state":            graphState(issue.Closed),
		"createdAt":        issue.CreatedAt,
		"issueType":        graphFields{"name": issue.Type},
		"labels":           graphPage(labels, ""),
		"milestone":        graphFields{"title": issue.Milestone},
		"timelineItems":    timeline,
		"blockedBy":        blockedBy,
		"subIssuesSummary": graphFields{"total": len(issue.SubIssues)},
	}
}

func graphChild(child issues.GraphSubIssue, createdAt time.Time) graphFields {
	var events []graphFields
	if !child.ChangedAt.Equal(createdAt) {
		events = append(events, graphEvent(issues.GraphStateEvent{At: child.ChangedAt, Closed: child.Closed}))
	}
	return graphFields{"state": graphState(child.Closed), "createdAt": createdAt, "timelineItems": graphPage(events, "")}
}

func graphEvent(event issues.GraphStateEvent) graphFields {
	name := "ReopenedEvent"
	if event.Closed {
		name = "ClosedEvent"
	}
	return graphFields{"__typename": name, "createdAt": event.At}
}

func graphBlocker(number int, repo string) graphFields {
	return graphFields{"number": number, "repository": graphFields{"nameWithOwner": repo}}
}
