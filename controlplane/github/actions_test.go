package github

import (
	"net/http"
	"testing"
)

// Reject a loose version match, a draft or a non-prerelease as a candidate,
// or using target_commitish instead of resolving the tag.
func TestCandidatePublishedAtTagCommit(t *testing.T) {
	fake := fakeGitHub(t, false, func(http.ResponseWriter, fakeQuery) {})
	fake.rest = func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/releases":
			reply(t, w, []map[string]any{
				{"tag_name": "v2026.12.10-rc.1", "prerelease": true, "target_commitish": "other-version"},
				{"tag_name": "v2026.12.1-rc.1", "prerelease": true, "draft": true, "target_commitish": "draft"},
				{"tag_name": "v2026.12.1-custom", "target_commitish": "published-non-candidate"},
				{"tag_name": "v2026.12.1-rc.2", "prerelease": true, "target_commitish": "release/2026.12.1"},
			})
		case "/repos/o/r/commits/tags/v2026.12.1-rc.2":
			reply(t, w, map[string]string{"sha": "candidate-commit"})
		default:
			t.Errorf("unexpected candidate read %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}
	for _, commit := range []string{"other-version", "draft", "published-non-candidate", "release/2026.12.1", "candidate-commit"} {
		found, err := fake.CandidatePublished(t.Context(), "2026.12.1", commit)
		if want := commit == "candidate-commit"; err != nil || found != want {
			t.Errorf("candidate at %q = %v, %v, want %v", commit, found, err, want)
		}
	}
}

// Reject interpreting a missing, draft or pre-release version as a final,
// or interpreting a failed read as proof that the final is absent.
func TestFinalPublishedAtVersionTag(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   releasePublication
		want   bool
	}{
		{name: "published", status: http.StatusOK, want: true},
		{name: "draft", status: http.StatusOK, body: releasePublication{Draft: true}},
		{name: "pre-release", status: http.StatusOK, body: releasePublication{Prerelease: true}},
		{name: "missing", status: http.StatusNotFound},
		{name: "failed read", status: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := fakeGitHub(t, false, func(http.ResponseWriter, fakeQuery) {})
			fake.rest = func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/releases/tags/v2026.12.1" {
					t.Errorf("unexpected final read %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.status)
				reply(t, w, tc.body)
			}
			found, err := fake.FinalPublished(t.Context(), "2026.12.1")
			if found != tc.want || (err != nil) != (tc.status == http.StatusInternalServerError) {
				t.Fatalf("final lookup = %v, %v, want published = %v", found, err, tc.want)
			}
		})
	}
}
