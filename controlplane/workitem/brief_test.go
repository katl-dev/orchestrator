package workitem

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/queue"
	"github.com/katl-dev/orchestrator/review"
)

// The real admission boundary must exclude an outsider's issue comment and
// unrecorded PR text. Each source's withholding gets its own checkpoint.
func TestWorkItemBriefUsesOnlyAdmittedMaterial(t *testing.T) {
	f := setup(t)
	f.repo.issueAuthor = github.Actor{ID: 7}
	f.repo.issueTitle, f.repo.issueBody = "Issue title", "Issue body"
	f.repo.prs = []github.PR{{
		Number:  42,
		HeadOID: "head",
		State:   "OPEN",
		Title:   "raw title",
		Body:    "raw body",
		Author:  github.Actor{ID: botAccount, Bot: true},
	}}
	if err := RecordReview(t.Context(), f.store, issueNumber, Review{Generation: 1, Head: "head", Verdict: review.Changes}); err != nil {
		t.Fatal(err)
	}
	client := materialClient(t)
	f.material = admission.New(github.NewCache(client, nil, nil), client, heads.New(f.store, client), []int64{7})
	f.pass()
	f.noGrant()
	if err := f.store.RecordBranchActivity(t.Context(), []controlplane.ActivityEntry{{
		ID:      1,
		ActorID: 7,
		Ref:     "refs/heads/" + Branch(issueNumber),
		After:   "head",
		Type:    controlplane.ActivityPush,
	}}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.pass()
	grant := f.grant(implementer, 1)
	if grant.StartHead != "head" {
		t.Errorf("start head = %q", grant.StartHead)
	}
	for _, want := range []string{"Issue title", "Issue body", "trusted issue note", "trusted PR note"} {
		if !strings.Contains(grant.Brief, want) {
			t.Errorf("brief does not include %q", want)
		}
	}
	for _, withheld := range []string{"outsider note", "raw title", "raw body"} {
		if strings.Contains(grant.Brief, withheld) {
			t.Errorf("brief includes withheld text %q", withheld)
		}
	}
	events, err := f.store.Events(t.Context(), f.key)
	if err != nil {
		t.Fatal(err)
	}
	var withheldEvents int
	for _, event := range events {
		if strings.Contains(event.Cause, "withheld 1 texts") {
			withheldEvents++
		}
	}
	if withheldEvents != 2 {
		t.Fatalf("withholding events = %d, want one each for issue and PR: %+v", withheldEvents, events)
	}
}

// Reject a second issue read for the brief after the controller confirms
// direct delivery. That read could return a task that now requires planning.
func TestWorkItemDirectBriefUsesConfirmedIssue(t *testing.T) {
	f := setup(t, riskLabelConfig)
	f.repo.liveLabels = map[string]github.Attribution{issues.NoPlanLabel: {}}
	f.repo.issueAuthor = github.Actor{ID: 7}
	f.repo.issueTitle, f.repo.issueBody = "Direct task", "The confirmed issue body."
	client := materialClientWithIssues(t, map[int]string{
		issueNumber: `{"number":7,"state":"OPEN","title":"Risky task","body":"The issue changed after confirmation.","labels":{"nodes":[{"name":"kindling/no-plan"},{"name":"risk/change"}]},"issueFieldValues":{"nodes":[]},"author":{"__typename":"User","databaseId":7}}`,
	})
	f.material = admission.New(github.NewCache(client, nil, nil), client, heads.New(f.store, client), []int64{7})

	f.pass()
	grant := f.grant(implementer, 1)
	if f.repo.freshReads != 1 || !strings.Contains(grant.Brief, "Direct task\n\nThe confirmed issue body.") ||
		strings.Contains(grant.Brief, "The issue changed after confirmation.") {
		t.Fatalf("dispatch made %d live reads from the issue source and granted brief %q", f.repo.freshReads, grant.Brief)
	}
}

func TestWorkItemBriefUsesRecordedPullRequestText(t *testing.T) {
	const title = "raw title"
	const liveBody = "raw body"
	for _, tc := range []struct {
		name     string
		recorded queue.Text
		admitted bool
	}{
		{"published text", queue.Text{PR: 42, Title: title, Body: liveBody}, true},
		{"edited on GitHub", queue.Text{PR: 42, Title: title, Body: "published body"}, false},
		{"text belongs to an earlier PR", queue.Text{PR: 41, Title: title, Body: liveBody}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			client := materialClient(t)
			f.material = admission.New(github.NewCache(client, nil, nil), client, heads.New(f.store, client), []int64{7})
			if err := RecordPullRequestText(t.Context(), f.store, issueNumber, tc.recorded.PR, tc.recorded.Title, tc.recorded.Body); err != nil {
				t.Fatal(err)
			}
			_, item := f.phase("admitted")
			brief, ok, err := f.brief(t.Context(), item, Facts{PR: &PRFact{Number: 42}}, &controlplane.Grant{Role: implementer}, &controlplane.ResultContext{}, 1, "", "Done when")
			if err != nil || !ok {
				t.Fatalf("brief admitted = %t, error = %v", ok, err)
			}
			if strings.Contains(brief, title) != tc.admitted || strings.Contains(brief, liveBody) != tc.admitted ||
				!strings.Contains(brief, "trusted PR note") || strings.Contains(brief, "published body") {
				t.Fatalf("brief has unexpected pull request material: %q", brief)
			}
		})
	}
}

func materialClient(t *testing.T, additionalIssueComments ...string) *github.Client {
	t.Helper()
	return materialClientWithIssues(t, nil, additionalIssueComments...)
}

// materialClientWithIssues serves each numbered issue's GraphQL node from
// issueNodes, and issue 7 otherwise.
func materialClientWithIssues(t *testing.T, issueNodes map[int]string, additionalIssueComments ...string) *github.Client {
	t.Helper()
	return materialClientWithConversation(t, issueNodes, additionalIssueComments, nil)
}

func materialClientWithConversation(t *testing.T, issueNodes map[int]string, additionalIssueComments, additionalPRComments []string) *github.Client {
	t.Helper()
	issueComments := []string{
		`{"fullDatabaseId":"1","author":{"__typename":"User","databaseId":7},"body":"trusted issue note"}`,
		`{"fullDatabaseId":"2","author":{"__typename":"User","databaseId":8},"body":"outsider note"}`,
	}
	prComments := []string{
		`{"fullDatabaseId":"3","author":{"__typename":"User","databaseId":7},"body":"trusted PR note"}`,
	}
	withTrustedComments := func(nodes, bodies []string) []string {
		for i, comment := range bodies {
			body, err := json.Marshal(comment)
			if err != nil {
				t.Fatal(err)
			}
			nodes = append(nodes, fmt.Sprintf(`{"fullDatabaseId":"%d","author":{"__typename":"User","databaseId":7},"body":%s}`, i+4, body))
		}
		return nodes
	}
	issueComments = withTrustedComments(issueComments, additionalIssueComments)
	prComments = withTrustedComments(prComments, additionalPRComments)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body string
		switch r.URL.Path {
		case "/repos/o/r/installation":
			body = `{"id":123}`
		case "/app/installations/123/access_tokens":
			if err := json.NewEncoder(w).Encode(map[string]any{"token": "token", "expires_at": time.Now().Add(time.Hour)}); err != nil {
				t.Errorf("write token response: %v", err)
			}
			return
		case "/app":
			body = `{"id":42,"slug":"seter"}`
		case "/users/seter[bot]":
			body = `{"id":99}`
		case "/repos/o/r/activity":
			body = `[]`
		case "/graphql":
			var req struct {
				Query     string
				Variables struct{ Number int }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			var data string
			switch node, ok := issueNodes[req.Variables.Number]; {
			case strings.HasPrefix(req.Query, "query Issue(") && ok:
				data = `"issue":` + node
			case strings.HasPrefix(req.Query, "query Issue("):
				data = `"issue":{"number":7,"state":"OPEN","title":"Issue title","body":"Issue body","issueFieldValues":{"nodes":[]},"author":{"__typename":"User","databaseId":7}}`
			case strings.HasPrefix(req.Query, "query IssueComments("):
				data = `"issue":{"comments":{"nodes":[` + strings.Join(issueComments, ",") + `]}}`
			case strings.HasPrefix(req.Query, "query PR("):
				data = `"pullRequest":{"number":42,"state":"OPEN","title":"raw title","body":"raw body","author":{"__typename":"Bot","databaseId":99}}`
			case strings.HasPrefix(req.Query, "query PRComments("):
				data = `"pullRequest":{"comments":{"nodes":[` + strings.Join(prComments, ",") + `]}}`
			case strings.HasPrefix(req.Query, "query Reviews("):
				data = `"pullRequest":{"reviews":{"nodes":[]}}`
			default:
				t.Errorf("unexpected GraphQL query %q", req.Query)
				http.Error(w, "unexpected query", http.StatusBadRequest)
				return
			}
			body = `{"data":{"repository":{` + data + `}}}`
		default:
			t.Errorf("unexpected GitHub path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write fake GitHub response for %s: %v", r.URL.Path, err)
		}
	}))
	t.Cleanup(server.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	client, err := github.NewClient(server.URL, "o/r", "42",
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	if err != nil {
		t.Fatal(err)
	}
	return client
}
