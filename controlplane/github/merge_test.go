package github

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
)

// Rejects omitting the empty validated body, which lets GitHub choose a
// different message, and squash writes without the reviewed SHA.
func TestSquashMergeSendsValidatedMessage(t *testing.T) {
	fake := fakeGitHub(t, false, nil)
	fake.rest = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/repos/o/r/pulls/24/merge" {
			t.Errorf("unexpected merge request %s %s", r.Method, r.URL.Path)
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		body, present := payload["commit_message"]
		if payload["merge_method"] != "squash" || payload["sha"] != "reviewed" ||
			payload["commit_title"] != "Validated title (#24)" || body != "" || !present {
			t.Errorf("merge payload = %+v", payload)
		}
		reply(t, w, map[string]bool{"merged": true})
	}
	if err := fake.SquashMerge(t.Context(), 24, "reviewed", "Validated title", ""); err != nil {
		t.Fatal(err)
	}
}

// Reject dropped conclusions, incorrect link precedence and App or name
// filtering when reading merge evidence.
func TestMergeCheckRunsReadsConclusionsAndEvidenceLinks(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/commits/group-commit/check-runs" ||
			query.Get("filter") != "all" || query.Get("per_page") != "100" || query.Has("check_name") {
			t.Errorf("unexpected check list request %s %s", r.Method, r.URL)
		}
		_, _ = w.Write([]byte(`{"check_runs":[
			{"name":"CI","app":{"id":99},"conclusion":"failure","html_url":"https://example.com/ci","details_url":"https://example.com/details","url":"https://example.com/api"},
			{"name":"VM","conclusion":"timed_out","details_url":"https://example.com/vm","url":"https://example.com/api"},
			{"name":"Build","conclusion":"cancelled","url":"https://example.com/api"}
		]}`))
	}
	want := []MergeCheckRun{
		{Name: "CI", URL: "https://example.com/ci", Conclusion: "failure"},
		{Name: "VM", URL: "https://example.com/vm", Conclusion: "timed_out"},
		{Name: "Build", URL: "https://example.com/api", Conclusion: "cancelled"},
	}
	got, err := api.MergeCheckRuns(t.Context(), "group-commit")
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("MergeCheckRuns = (%+v, %v), want %+v", got, err, want)
	}
}
