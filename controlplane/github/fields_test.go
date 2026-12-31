package github

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
)

func fieldValues(nodes ...map[string]any) map[string]any {
	return map[string]any{"nodes": nodes}
}

func singleSelectValue(field, option string) map[string]any {
	return map[string]any{
		"__typename": "IssueFieldSingleSelectValue",
		"name":       option,
		"field":      map[string]string{"name": field},
	}
}

// Reject snapshots that lose single-select values, treat a null read as an
// empty issue, or miss a field-only edit when its update time did not change.
func TestResyncIssueFieldValues(t *testing.T) {
	var values any = fieldValues(singleSelectValue("Priority", "High"), singleSelectValue("Size", "Small"),
		map[string]any{"__typename": "IssueFieldTextValue", "name": "Text", "field": map[string]string{"name": "Notes"}})
	fake := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		node := map[string]any{"number": 1, "state": "OPEN", "issueFieldValues": values}
		switch {
		case strings.HasPrefix(req.Query, "query Issue("):
			if !strings.Contains(req.Query, "issueFieldValues(first: 25)") {
				t.Error("issue query omits the field values page")
			}
			repositoryReply(t, w, "issue", node)
		case strings.HasPrefix(req.Query, "query Issues("):
			if !strings.Contains(req.Query, "issueFieldValues(first: 25)") {
				t.Error("issues query omits the field values page")
			}
			repositoryReply(t, w, "issues", map[string]any{"nodes": []any{
				node,
				map[string]any{"number": 2, "state": "OPEN", "issueFieldValues": json.RawMessage(`{"nodes":[]}`)},
			}})
		case strings.HasPrefix(req.Query, "query PRs("):
			repositoryReply(t, w, "pullRequests", map[string]any{})
		default:
			t.Errorf("unexpected query: %s", req.Query)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	var queued []int
	cache := NewCache(fake.Client, func(n int) { queued = append(queued, n) }, nil)
	check := func(number int, want map[string]string) {
		t.Helper()
		issue, err := cache.KnownIssue(t.Context(), number)
		if err != nil || !maps.Equal(issue.FieldValues, want) {
			t.Fatalf("issue #%d field values = %v, error = %v, want %v", number, issue.FieldValues, err, want)
		}
	}
	if err := cache.resync(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	initial := map[string]string{"Priority": "High", "Size": "Small"}
	check(1, initial)
	check(2, nil)

	queued = nil
	values = nil
	if _, err := cache.RefreshIssue(t.Context(), 1); err == nil {
		t.Fatal("fresh read accepted a null issueFieldValues connection")
	}
	if err := cache.resync(t.Context(), true); err == nil {
		t.Fatal("resync accepted a null issueFieldValues connection")
	}
	check(1, initial)
	if len(queued) != 0 {
		t.Fatalf("failed resync queued %v", queued)
	}

	values = fieldValues(singleSelectValue("Priority", "Low"), singleSelectValue("Size", "Small"))
	if err := cache.resync(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	check(1, map[string]string{"Priority": "Low", "Size": "Small"})
	if !slices.Equal(queued, []int{1}) {
		t.Fatalf("field-only change queued %v, want [1]", queued)
	}
}

// Reject a receiver that accepts the signed deliveries but leaves the cached
// issue fresh for either action.
func TestIssueFieldWebhooksRefreshIssue(t *testing.T) {
	values := map[string]any{"nodes": []any{}}
	fake := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		repositoryReply(t, w, "issue", map[string]any{
			"number":           req.Variables.Number,
			"state":            "OPEN",
			"issueFieldValues": values,
		})
	})
	var queued []int
	cache := NewCache(fake.Client, func(n int) { queued = append(queued, n) }, nil)
	handler := NewWebhook(cache, "secret", WebhookCallbacks{})
	if _, err := cache.Issue(t.Context(), 42); err != nil {
		t.Fatal(err)
	}
	for i, action := range []string{"field_added", "field_removed"} {
		var want map[string]string
		if action == "field_added" {
			values = fieldValues(singleSelectValue("Priority", "High"))
			want = map[string]string{"Priority": "High"}
		} else {
			values = map[string]any{"nodes": []any{}}
		}
		body := `{"action":"` + action + `",` + strings.TrimPrefix(issueDelivery, "{")
		if status := webhookRequest(handler, "issues", action, body, webhookSignature("secret", body)); status != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", action, status)
		}
		issue, err := cache.KnownIssue(t.Context(), 42)
		if err != nil || !maps.Equal(issue.FieldValues, want) || fake.calls != i+2 {
			t.Fatalf("%s field values = %v after %d reads, error = %v, want %v after %d reads",
				action, issue.FieldValues, fake.calls, err, want, i+2)
		}
	}
	if !slices.Equal(queued, []int{42, 42}) {
		t.Fatalf("queued %v, want [42 42]", queued)
	}
}

// Reject a partial field list replacing a complete one, or field failures
// preventing the config from being recorded from the same response.
func TestResyncRecordsRepositoryIssueFields(t *testing.T) {
	var response string
	fake := fakeTargetResync(t, func(w http.ResponseWriter) {
		reply(t, w, json.RawMessage(response))
	})
	var recordedCommit string
	var finishPass context.CancelFunc
	cache := NewCache(fake.Client, nil, func(data []byte, commit string) error {
		if string(data) != "config "+commit {
			t.Errorf("config data = %q for %q", data, commit)
		}
		recordedCommit = commit
		finishPass()
		return nil
	})
	want := []issues.SingleSelectField{
		{ID: "P", DatabaseID: 9007199254740993, Name: "Priority", Options: []string{"High", "Low"}},
		{ID: "S", DatabaseID: 24, Name: "Size", Options: []string{"Small"}},
	}
	for _, tc := range []struct {
		commit, fields, errors string
		want                   []issues.SingleSelectField
	}{
		{commit: "a", fields: `null`},
		{
			commit: "b",
			fields: `{"nodes":[
			{"__typename":"IssueFieldSingleSelect","id":"P","fullDatabaseId":"9007199254740993","name":"Priority","options":[{"name":"High"},{"name":"Low"}]},
			{"__typename":"IssueFieldText","name":"Notes"},
			{"__typename":"IssueFieldSingleSelect","id":"S","fullDatabaseId":24,"name":"Size","options":[{"name":"Small"}]}
		]}`,
			want: want,
		},
		{commit: "c", fields: `null`, want: want},
		{commit: "d", fields: `{"nodes":[null]}`, errors: `,"errors":[{"message":"field read failed","path":["repository","issueFields","nodes",0]}]`, want: want},
		{commit: "e", fields: `{"nodes":[{"__typename":"IssueFieldSingleSelect","fullDatabaseId":"invalid"}]}`, want: want},
		{commit: "f", fields: `{"nodes":[]}`, want: []issues.SingleSelectField{}},
	} {
		response = `{"data":{"repository":{"issueFields":` + tc.fields +
			`,"defaultBranchRef":{"target":{"oid":"` + tc.commit + `","file":{"object":{"text":"config ` + tc.commit + `"}}}}}}` +
			tc.errors + `}`
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		finishPass = cancel
		log := slog.New(slog.NewTextHandler(t.Output(), nil))
		cache.Run(ctx, log)
		cancel()
		if recordedCommit != tc.commit {
			t.Fatalf("resync recorded commit %q, want %q", recordedCommit, tc.commit)
		}
		fields, ok := cache.IssueFields()
		if ok != (tc.want != nil) || !reflect.DeepEqual(fields, tc.want) {
			t.Fatalf("after %s, IssueFields = (%+v, %t), want (%+v, %t)", tc.commit, fields, ok, tc.want, tc.want != nil)
		}
	}
}
