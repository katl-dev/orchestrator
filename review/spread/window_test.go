package spread

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/gitdiff"
)

// A deletion in another hunk must not offset a new test, and newly added or
// removed files and blank-only deletions are outside the maintenance proxy.
func TestWindowTestEdits(t *testing.T) {
	patch := filePatch("replacement_test.go", "@@ -1 +1 @@\n-assert old\n+assert new\n") +
		filePatch("growing_test.go", "@@ -1,3 +1 @@\n-a\n-b\n-c\n+new\n@@ -8,0 +8 @@\n+new case\n") +
		filePatch("blank_test.go", "@@ -1 +1 @@\n- \n+\t\n") +
		"diff --git a/added_test.go b/added_test.go\n--- /dev/null\n+++ b/added_test.go\n@@ -0,0 +1 @@\n+new\n" +
		"diff --git a/removed_test.go b/removed_test.go\n--- a/removed_test.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-old\n"
	var hunks []*residualHunk
	for h := range gitdiff.Hunks(patch) {
		hunks = append(hunks, newResidualHunk(h))
	}
	if got := testEdits(hunks, testClass); !slices.Equal(got, []string{"replacement_test.go"}) {
		t.Fatalf("test edit proxy = %v", got)
	}
	if got := gainingFiles(hunks, testClass); !slices.Equal(got, []string{"added_test.go", "growing_test.go"}) {
		t.Fatalf("gaining files = %v", got)
	}
}

// A root (or shallow boundary) cannot be treated as one first-parent step.
func TestWindowRejectsShortHistory(t *testing.T) {
	git := func(args ...string) ([]byte, error) {
		switch args[0] {
		case "rev-list":
			return []byte("head parent\nparent\n"), nil
		case "diff-tree":
			return nil, nil
		default:
			t.Fatalf("unexpected git command %v", args)
			return nil, nil
		}
	}
	if _, err := ReadWindow(git, "head", 2, testClass); err == nil {
		t.Fatal("incomplete history accepted as a full window")
	}
}

// Reject evidence which hides recent commit IDs, omits the unavailable-text
// marker, or admits more contributors, paths, lines or bytes than the bounds.
func TestWindowEvidenceBounds(t *testing.T) {
	w := Window{}
	var paths []ChangedPath
	for i := range 7 {
		paths = append(paths, ChangedPath{Path: fmt.Sprintf("%d.go", i), Class: Code})
	}
	for i := range 7 {
		w.Changes = append(w.Changes, Change{
			Commit: fmt.Sprintf("commit%d", i),
			Parent: fmt.Sprintf("parent%d", i),
			PR:     i + 1,
			Paths:  paths,
		})
	}
	var selected []Signal
	for range 5 {
		selected = append(selected, Signal{
			Key:       Key{Measure: Wide, Class: Code},
			Count:     7,
			Threshold: 4,
			Support:   []int{0, 1, 2, 3, 4, 5, 6},
		})
	}
	hunk := "@@ -1,15 +1,15 @@\n" + strings.Repeat("-old\n", 15) + strings.Repeat("+new\n", 15)
	patch := filePatch("1.go", hunk) +
		filePatch("2.go", "@@ -1 +1 @@\n-short\n+"+strings.Repeat("\\界", evidenceBytes)+"\n")
	git := func(args ...string) ([]byte, error) {
		if args[0] == "diff-tree" {
			var raw strings.Builder
			for _, p := range paths {
				fmt.Fprintf(&raw, ":100644 100644 old new M\x00%s\x00", p.Path)
			}
			return []byte(raw.String()), nil
		}
		if args[0] != "diff" {
			t.Fatalf("unexpected command %v", args)
		}
		return []byte(patch), nil
	}
	evidence, err := w.Evidence(git, selected)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(evidence)
	if err != nil || len(encoded) > evidenceBytes {
		t.Fatalf("evidence size %d: %v", len(encoded), err)
	}
	for _, e := range evidence {
		if len(e.Changes) != 5 || e.OmittedChanges != 2 || e.Changes[0].Commit != "commit6" ||
			e.Changes[0].PR != 7 || e.Changes[4].Commit != "commit2" {
			t.Fatalf("contributors = %+v", e)
		}
		for _, c := range e.Changes {
			if len(c.Paths) > 5 || c.OmittedPaths != 7-len(c.Paths) {
				t.Fatalf("paths = %+v", c)
			}
			for _, p := range c.Paths {
				if len(p.Lines) > 20 {
					t.Fatalf("too many lines for %s", p.Path)
				}
			}
		}
		first := e.Changes[0].Paths
		if len(first) < 3 || !first[0].Unavailable || len(first[1].Lines) != 20 || first[1].OmittedLines != 10 ||
			first[1].Lines[0] != "-old" || first[1].Lines[19] != "+new" || first[2].OmittedLines != 1 {
			t.Fatalf("first excerpts = %+v", first)
		}
	}
}
