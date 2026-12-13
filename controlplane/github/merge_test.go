package github

import (
	"encoding/json"
	"net/http"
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
