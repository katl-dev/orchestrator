package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// Two rebased commits can carry the same change despite different trees.
// Comparing only paths or new blobs would also equate changes with different
// modes, binary contents or starting blobs.
func TestCommitChangeComparesBothTreeEntries(t *testing.T) {
	fake := fakeGitHub(t, false, func(w http.ResponseWriter, req fakeQuery) {
		if !strings.HasPrefix(req.Query, "query CommitChange(") {
			t.Errorf("unexpected GraphQL query %q", req.Query)
		}
		reply(t, w, map[string]any{"data": map[string]any{"repository": map[string]any{
			"defaultBranchRef": map[string]any{"target": map[string]string{"oid": "live-default"}},
			"object":           map[string]any{"tree": map[string]string{"oid": req.Variables.Commit}},
		}}})
	})
	const basePath = "/repos/o/r/"
	type file struct{ mode, blob, unrelated string }
	trees := map[string]file{
		"base":       {"100644", "old", "before-rebase"},
		"head":       {"100644", "new", "before-rebase"},
		"later-base": {"100644", "old", "after-rebase"},
		"rebased":    {"100644", "new", "after-rebase"},
		"mode":       {"100755", "new", "before-rebase"},
		"binary":     {"100644", "different", "before-rebase"},
		"old-base":   {"100644", "different-old", "before-rebase"},
		"other-old":  {"100644", "new", "before-rebase"},
	}
	fake.rest = func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, basePath+"compare/live-default..."):
			if r.URL.RawQuery != "per_page=1" {
				t.Errorf("compare query = %s", r.URL.RawQuery)
			}
			base := "base"
			switch strings.TrimPrefix(r.URL.Path, basePath+"compare/live-default...") {
			case "rebased":
				base = "later-base"
			case "other-old":
				base = "old-base"
			}
			reply(t, w, map[string]any{
				"merge_base_commit": map[string]any{"sha": base + "-commit", "commit": map[string]any{"tree": map[string]string{"sha": base}}},
				"files":             []map[string]string{{"filename": "unused"}},
			})
		case strings.HasPrefix(r.URL.Path, basePath+"git/trees/"):
			oid := strings.TrimPrefix(r.URL.Path, basePath+"git/trees/")
			tree, ok := trees[oid]
			if !ok || r.URL.RawQuery != "recursive=1" {
				t.Errorf("unexpected tree request %s", r.URL)
				http.NotFound(w, r)
				return
			}
			reply(t, w, map[string]any{"truncated": false, "tree": []map[string]string{
				{"path": "asset", "type": "tree", "mode": "040000", "sha": oid + "-asset"},
				{"path": "asset/file.bin", "type": "blob", "mode": tree.mode, "sha": tree.blob},
				{"path": "unchanged.txt", "type": "blob", "mode": "100644", "sha": tree.unrelated},
			}})
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}
	head, err := fake.CommitChange(t.Context(), "head")
	if err != nil {
		t.Fatal(err)
	}
	if paths := slices.Collect(head.Paths()); !slices.Equal(paths, []string{"asset/file.bin"}) {
		t.Fatalf("changed paths = %v, want only the binary file", paths)
	}
	for _, tc := range []struct {
		commit string
		equal  bool
	}{{"rebased", true}, {"mode", false}, {"binary", false}, {"other-old", false}} {
		other, err := fake.CommitChange(t.Context(), tc.commit)
		if err != nil {
			t.Fatal(err)
		}
		if head.Equal(other) != tc.equal {
			t.Errorf("head compared with %s should have equality %v", tc.commit, tc.equal)
		}
	}
}

func TestCommitChangeRejectsIncompleteEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, branch, object, base, headTree string
		truncated                            bool
	}{
		{"missing default head", "null", `{"tree":{"oid":"head"}}`, "", "", false},
		{"missing commit", `{"target":{"oid":"default"}}`, "null", "", "", false},
		{"missing commit tree", `{"target":{"oid":"default"}}`, `{"tree":null}`, "", "", false},
		{"missing merge base", `{"target":{"oid":"default"}}`, `{"tree":{"oid":"head"}}`, "null", "", false},
		{"missing merge base tree", `{"target":{"oid":"default"}}`, `{"tree":{"oid":"head"}}`, `{"sha":"base"}`, "", false},
		{
			"truncated tree", `{"target":{"oid":"default"}}`, `{"tree":{"oid":"head"}}`,
			`{"sha":"base","commit":{"tree":{"sha":"base-tree"}}}`,
			`{"truncated":true,"tree":[{"path":"a","type":"blob","mode":"100644","sha":"blob"}]}`, true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := fakeGitHub(t, false, func(w http.ResponseWriter, _ fakeQuery) {
				reply(t, w, json.RawMessage(fmt.Sprintf(`{"data":{"repository":{"defaultBranchRef":%s,"object":%s}}}`, tc.branch, tc.object)))
			})
			fake.rest = func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/o/r/compare/default...head":
					if tc.base != "" {
						reply(t, w, json.RawMessage(fmt.Sprintf(`{"merge_base_commit":%s}`, tc.base)))
						return
					}
				case "/repos/o/r/git/trees/base-tree":
					if tc.headTree != "" {
						reply(t, w, json.RawMessage(`{"truncated":false,"tree":[]}`))
						return
					}
				case "/repos/o/r/git/trees/head":
					if tc.headTree != "" {
						reply(t, w, json.RawMessage(tc.headTree))
						return
					}
				}
				t.Errorf("unexpected request %s", r.URL)
				http.NotFound(w, r)
			}
			change, err := fake.CommitChange(t.Context(), "head")
			if err == nil || errors.Is(err, ErrTruncatedTree) != tc.truncated {
				t.Fatalf("change error = %v, want an error (truncated: %v)", err, tc.truncated)
			}
			if paths := slices.Collect(change.Paths()); len(paths) != 0 {
				t.Errorf("incomplete change reports paths %v", paths)
			}
		})
	}
}
