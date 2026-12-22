package github

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/gitdiff"
)

// Reject following commit pages, counting rename paths toward the file cap,
// or returning an incomplete read as an empty diff.
func TestChangedPaths(t *testing.T) {
	const commit = "3333333333333333333333333333333333333333"
	for _, test := range []struct {
		name      string
		files     int
		truncated bool
		wantError bool
	}{
		{name: "rename", files: 1},
		{name: "under cap", files: 299},
		{name: "at cap", files: 300, truncated: true},
		{name: "empty"},
		{name: "missing files", wantError: true},
		{name: "HTTP error", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := fakeGitHub(t, false, nil)
			files := make([]map[string]string, test.files)
			var want []string
			for i := range files {
				name := fmt.Sprintf("new/%d", i)
				files[i] = map[string]string{"filename": name}
				want = append(want, name)
				if i == 0 {
					files[i]["status"] = "renamed"
					files[i]["previous_filename"] = "old/file"
					want = append(want, "old/file")
				}
			}
			api.rest = func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.EscapedPath() != "/repos/o/r/compare/release%2F1..."+commit ||
					r.URL.Query().Get("page") == "2" {
					t.Errorf("unexpected comparison request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				switch test.name {
				case "missing files":
					reply(t, w, map[string]any{"commits": []string{}})
				case "HTTP error":
					w.WriteHeader(http.StatusServiceUnavailable)
				default:
					w.Header().Set("Link", fmt.Sprintf("<%s%s?page=2>; rel=\"next\"", api.baseURL, r.URL.EscapedPath()))
					reply(t, w, map[string]any{"files": files})
				}
			}
			got, err := api.ChangedPaths(t.Context(), "release/1", commit)
			if (err != nil) != test.wantError || got.Truncated != test.truncated || !slices.Equal(got.Paths, want) {
				t.Fatalf("ChangedPaths = %d paths, truncated %t, error %v, want %d paths, truncated %t, error %t",
					len(got.Paths), got.Truncated, err, len(want), test.truncated, test.wantError)
			}
		})
	}
}

// Reject comparing from the merge base, ignoring mode changes, mentioning
// directory entries, or using a partial or missing tree as complete evidence.
func TestTreeDiff(t *testing.T) {
	before := []treeEntry{
		{Path: "bin/tool", Mode: "100644", Type: "blob", SHA: "tool"},
		{Path: "bin", Mode: "040000", Type: "tree", SHA: "old-directory"},
		{Path: "old", Mode: "100644", Type: "blob", SHA: "same-file"},
		{Path: "module", Mode: "160000", Type: "commit", SHA: "module"},
	}
	after := []treeEntry{
		{Path: "bin/tool", Mode: "100755", Type: "blob", SHA: "tool"},
		{Path: "bin", Mode: "040000", Type: "tree", SHA: "new-directory"},
		{Path: "new", Mode: "100644", Type: "blob", SHA: "same-file"},
		{Path: "module", Mode: "160000", Type: "commit", SHA: "module"},
	}
	for _, test := range []struct {
		name, truncated, missing string
	}{
		{name: "mode and rename"},
		{name: "truncated from", truncated: "from"},
		{name: "truncated to", truncated: "to"},
		{name: "missing from", missing: "from"},
		{name: "missing to", missing: "to"},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := fakeGitHub(t, false, nil)
			api.rest = func(w http.ResponseWriter, r *http.Request) {
				const path = "/repos/o/r/git/trees/"
				trees := map[string][]treeEntry{path + "from": before, path + "to": after}
				tree, ok := trees[r.URL.Path]
				if r.Method != http.MethodGet || !ok || r.URL.Query().Get("recursive") != "1" {
					t.Errorf("unexpected tree request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				data := map[string]any{"truncated": r.URL.Path == path+test.truncated}
				if r.URL.Path != path+test.missing {
					data["tree"] = tree
				}
				reply(t, w, data)
			}
			got, err := api.TreeDiff(t.Context(), "from", "to")
			if test.missing != "" {
				if err == nil {
					t.Fatalf("TreeDiff accepted a missing tree: %+v", got)
				}
				return
			}
			if err != nil || got.Truncated != (test.truncated != "") || !slices.Equal(got.Paths, []string{"bin/tool", "new", "old"}) {
				t.Fatalf("TreeDiff = (%+v, %v)", got, err)
			}
		})
	}
}

// Rejects treating context lines as additions or using a partial comparison
// to cap a new finding.

// Reject a comparison format that cannot be parsed by the shared hunk parser,
// and treating an incomplete comparison as a complete earlier-head diff.
func TestComparePatchesHunks(t *testing.T) {
	for _, base := range []string{"before", "other"} {
		api := fakeGitHub(t, false, nil)
		api.rest = func(w http.ResponseWriter, r *http.Request) {
			reply(t, w, map[string]any{
				"files": []map[string]string{
					{"filename": "new file.go", "previous_filename": "old file.go", "patch": "@@ -1 +1 @@\n-before\n+after"},
				},
				"merge_base_commit": map[string]string{"sha": base},
			})
		}
		patch, err := api.ComparePatches(t.Context(), "before", "after")
		hunks := slices.Collect(gitdiff.Hunks(string(patch)))
		if err != nil || len(hunks) != 1 || hunks[0].Old.Path != "old file.go" || hunks[0].New.Path != "new file.go" {
			t.Fatalf("patch hunks = %+v (%v)", hunks, err)
		}
		if strings.HasPrefix(string(patch), "Comparison incomplete") != (base != "before") {
			t.Fatalf("comparison completeness = %q", patch)
		}
	}
}
