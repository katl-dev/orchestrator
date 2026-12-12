package review

import (
	"slices"
	"strings"
	"testing"
)

// These cases reject matching by line number, accepting uncited changes,
// matching equal text across files, and using sets in place of multisets.
func TestCheckNitDiff(t *testing.T) {
	// The reviewer listed these lines when they were at lines 10 through 12.
	rename := []LineEdit{
		{Path: "counter.go", Text: new("n := count(items)"), Replace: []string{"itemCount := count(items)"}},
		{Path: "counter.go", Text: new("log(n)"), Replace: []string{"log(itemCount)"}},
		{Path: "counter.go", Text: new("return n"), Replace: []string{"return itemCount"}},
	}
	const headers = "diff --git a/counter.go b/counter.go\nindex 111..222 100644\n--- a/counter.go\n+++ b/counter.go\n"
	const firstHunk = "@@ -40 +40 @@\n-\t\tn := count(items)\n+    itemCount := count(items)\n"
	const moved = firstHunk + "@@ -42,2 +42,2 @@\n-  log(n) \n-  return n\n+\tlog(itemCount)\n+   return itemCount\n"
	const valueChange = `@@ -50 +50 @@
-input := strings.Repeat("x", n-1)
+input := strings.Repeat("x", n)
`
	for _, tc := range []struct {
		name     string
		diff     string
		edits    []LineEdit
		wantFile string
		wantLine string
	}{
		{name: "moved lines", diff: headers + moved, edits: rename},
		{name: "subset of listed edits", diff: headers + firstHunk, edits: rename},
		{name: "uncited reference", diff: headers + moved, edits: rename[:2], wantFile: "counter.go", wantLine: "return n"},
		{name: "unlisted value change", diff: headers + moved + valueChange, edits: rename, wantFile: "counter.go", wantLine: "n-1"},
		{name: "duplicate removal", diff: headers + "@@ -1,2 +0,0 @@\n-return n\n-\treturn n\n", edits: rename[2:], wantFile: "counter.go", wantLine: "return n"},
		{name: "duplicate replacement", diff: headers + "@@ -0,0 +1,2 @@\n+return itemCount\n+\treturn itemCount\n", edits: rename[2:], wantFile: "counter.go", wantLine: "return itemCount"},
		{name: "wrong file after listed file", diff: headers + moved + strings.ReplaceAll(headers, "counter.go", "other.go") + moved, edits: slices.Concat(rename, rename), wantFile: "other.go", wantLine: "n := count(items)"},
		{name: "context line", diff: headers + "@@ -39,2 +39,2 @@\n context\n-return n\n+return itemCount\n", edits: rename, wantFile: "counter.go", wantLine: "context"},
		{
			name:  "quoted paths and hunk lines resembling headers",
			diff:  "--- \"a/\\303\\251.go\"\n+++ \"b/\\303\\251.go\"\n@@ -1 +1 @@\n--- old\n+++ new\n\\ No newline at end of file\n",
			edits: []LineEdit{{Path: "é.go", Text: new("-- old"), Replace: []string{"++ new"}}},
		},
		{
			name:  "tab-terminated path and insertion",
			diff:  "--- a/a file.go\t\n+++ b/a file.go\t\n@@ -1,0 +2 @@\n+// comment\n",
			edits: []LineEdit{{Path: "a file.go", Replace: []string{"// comment"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckNitDiff(tc.diff, tc.edits)
			if tc.wantFile == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantFile) || !strings.Contains(err.Error(), tc.wantLine) {
				t.Errorf("got %v, want refusal naming %q and %q", err, tc.wantFile, tc.wantLine)
			}
		})
	}
}

// A scan that checks only hunk text would accept changes without hunks.
func TestCheckNitDiffRejectsFileChanges(t *testing.T) {
	for _, change := range []string{
		"rename from file.go\nrename to new.go",
		"copy from file.go\ncopy to new.go",
		"new file mode 100644",
		"deleted file mode 100644",
		"old mode 100644\nnew mode 100755",
		"Binary files a/file.go and b/file.go differ",
		"GIT binary patch",
		"--- /dev/null\n+++ b/file.go",
	} {
		first, _, _ := strings.Cut(change, "\n")
		t.Run(first, func(t *testing.T) {
			err := CheckNitDiff("diff --git a/file.go b/file.go\n"+change+"\n", nil)
			if err == nil || !strings.Contains(err.Error(), "file.go") || !strings.Contains(err.Error(), first) {
				t.Errorf("got %v, want refusal naming file.go and %q", err, first)
			}
		})
	}
}
