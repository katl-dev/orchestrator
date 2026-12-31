package github

import (
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/review"
)

// Reject following commit pages, counting rename paths toward the file cap,
// losing the details of a rename, or returning an incomplete read as an empty diff.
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
			files := make([]map[string]any, test.files)
			var want []string
			for i := range files {
				name := fmt.Sprintf("new/%d", i)
				files[i] = map[string]any{"filename": name}
				want = append(want, name)
				if i == 0 {
					files[i]["status"] = "renamed"
					files[i]["previous_filename"] = "old/file"
					files[i]["additions"] = 12
					files[i]["deletions"] = 3
					files[i]["patch"] = "rename patch"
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
			compared, err := api.CompareFiles(t.Context(), "release/1", commit)
			if (err != nil) != test.wantError || compared.Truncated != test.truncated || len(compared.Files) != test.files {
				t.Fatalf("CompareFiles = %d files, truncated %t, error %v", len(compared.Files), compared.Truncated, err)
			}
			if test.files != 0 {
				want := ComparedFile{
					Filename:         "new/0",
					PreviousFilename: "old/file",
					Status:           "renamed",
					Additions:        12,
					Deletions:        3,
					Patch:            "rename patch",
				}
				if compared.Files[0] != want {
					t.Errorf("first compared file = %+v, want %+v", compared.Files[0], want)
				}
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

// A cap requires evidence about the two heads and a complete patch for
// the path. A three-dot patch after a rewrite cannot supply that evidence.
func TestLineAdded(t *testing.T) {
	const patch = "@@ -8,2 +8,3 @@\n same\n+added\n also same"
	for _, test := range []struct {
		name      string
		patch     string
		line      int
		additions int
		deletions int
		files     int
		diverged  bool
		changed   bool
		truncated bool
		want      review.Added
	}{
		{name: "added", patch: patch, additions: 1, line: 9, files: 1, want: review.OnAddedLine},
		{name: "context", patch: patch, additions: 1, line: 10, files: 1, want: review.OffAddedLines},
		{name: "outside hunk", patch: patch, additions: 1, line: 11, files: 1, want: review.OffAddedLines},
		{name: "absent file", line: 9, want: review.OffAddedLines},
		{name: "missing file list", line: 9, files: -1, want: review.DiffUnreadable},
		{name: "missing patch", line: 9, files: 1, want: review.DiffUnreadable},
		{name: "short hunk even when line appears", patch: "@@ -8,2 +8,3 @@\n same\n+added", additions: 1, line: 9, files: 1, want: review.DiffUnreadable},
		{name: "omitted hunk with another addition", patch: patch, additions: 2, line: 18, files: 1, want: review.DiffUnreadable},
		{name: "omitted hunk with a deletion", patch: patch, additions: 1, deletions: 1, line: 18, files: 1, want: review.DiffUnreadable},
		{name: "complete patch with deletion", patch: patch + "\n@@ -18,1 +18,0 @@\n-removed", additions: 1, deletions: 1, line: 9, files: 1, want: review.OnAddedLine},
		{name: "omitted from capped file list", line: 9, files: 300, want: review.DiffUnreadable},
		{name: "rewrite with unchanged path", patch: patch, additions: 1, line: 9, files: 1, diverged: true, want: review.OffAddedLines},
		{name: "rewrite with changed path", patch: patch, additions: 1, line: 9, files: 1, diverged: true, changed: true, want: review.DiffUnreadable},
		{name: "rewrite with truncated tree", line: 9, diverged: true, truncated: true, want: review.DiffUnreadable},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := fakeGitHub(t, false, nil)
			at := reviewLocation(t, "live.go", test.line)
			api.rest = func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/o/r/compare/earlier...head":
					base := "earlier"
					if test.diverged {
						base = "merge-base"
					}
					response := map[string]any{"merge_base_commit": map[string]string{"sha": base}}
					if test.files >= 0 {
						files := make([]ComparedFile, test.files)
						if test.files == 1 {
							files[0] = ComparedFile{
								Filename:  at.Path(),
								Patch:     test.patch,
								Additions: test.additions,
								Deletions: test.deletions,
							}
						} else {
							for i := range files {
								files[i].Filename = fmt.Sprintf("other/%d", i)
							}
						}
						response["files"] = files
					}
					reply(t, w, response)
				case "/repos/o/r/git/trees/earlier", "/repos/o/r/git/trees/head":
					if !test.diverged {
						t.Error("read trees for an ancestral comparison")
					}
					sha := "same"
					if test.changed && r.URL.Path == "/repos/o/r/git/trees/head" {
						sha = "new"
					}
					reply(t, w, map[string]any{
						"truncated": test.truncated,
						"tree":      []treeEntry{{Path: at.Path(), Mode: "100644", Type: "blob", SHA: sha}},
					})
				default:
					t.Errorf("unexpected request %s", r.URL)
					http.NotFound(w, r)
				}
			}
			if got, err := api.LineAdded(t.Context(), "earlier", "head", at); err != nil || got != test.want {
				t.Fatalf("LineAdded = %v, %v; want %v", got, err, test.want)
			}
		})
	}
}
