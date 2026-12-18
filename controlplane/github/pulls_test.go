package github

import (
	"encoding/json"
	"maps"
	"net/http"
	"testing"
)

func TestPullRequestWrites(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		want := map[string]string{"title": "Fix parser", "body": "Summary"}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls":
			want["base"], want["head"] = "trunk", "seter/issue-7"
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/o/r/pulls/42":
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || !maps.Equal(payload, want) {
			t.Errorf("payload = %v, want %v (error %v)", payload, want, err)
		}
		reply(t, w, map[string]int{"id": 1001, "number": 42})
	}
	number, err := api.CreatePullRequest(t.Context(), "trunk", "seter/issue-7", "Fix parser", "Summary")
	if err != nil || number != 42 {
		t.Fatalf("CreatePullRequest = %d, %v", number, err)
	}
	if err := api.EditPullRequest(t.Context(), int(number), "Fix parser", "Summary"); err != nil {
		t.Fatal(err)
	}
}

func TestCreatePullRequestClassifiesDuplicateAsLanded(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		reply(t, w, map[string]any{
			"message": "Validation Failed",
			"errors":  []map[string]string{{"message": "A pull request already exists for o:seter/issue-7."}},
		})
	}
	_, err := api.CreatePullRequest(t.Context(), "trunk", "seter/issue-7", "Fix parser", "Summary")
	if got := ClassifyCreate(err); got != Landed {
		t.Fatalf("ClassifyCreate(%v) = %v, want Landed", err, got)
	}
}

func TestDefaultBranchReadsRepository(t *testing.T) {
	api := fakeGitHub(t, false, nil)
	branches := []string{"trunk", "main"}
	api.rest = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		reply(t, w, map[string]string{"default_branch": branches[0]})
		branches = branches[1:]
	}
	for _, want := range branches {
		branch, err := api.DefaultBranch(t.Context())
		if err != nil || branch != want {
			t.Fatalf("DefaultBranch = %q, %v, want %q", branch, err, want)
		}
	}
}
