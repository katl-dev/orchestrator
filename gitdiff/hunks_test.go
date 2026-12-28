package gitdiff

import (
	"reflect"
	"slices"
	"testing"
)

// A reader that mistakes body lines for file headers, strips indentation,
// loses quoted paths, or omits zero-count sides cannot preserve locations.
func TestHunks(t *testing.T) {
	const diff = `diff --git "a/\303\251.go" "b/\303\251.go"
--- "a/\303\251.go"
+++ "b/\303\251.go"
@@ -3 +4 @@
--- old
+++ new
@@ -8,0 +10,2 @@
+  first
+ second
diff --git a/deleted b/deleted
--- a/deleted
+++ /dev/null
@@ -1 +0,0 @@
-old
\ No newline at end of file
diff --git a/bin b/bin
Binary files a/bin and b/bin differ
`
	want := []Hunk{
		{Old: Range{"é.go", 3, 1}, New: Range{"é.go", 4, 1}, Lines: []string{"--- old", "+++ new"}},
		{Old: Range{"é.go", 8, 0}, New: Range{"é.go", 10, 2}, Lines: []string{"+  first", "+ second"}},
		{Old: Range{"deleted", 1, 1}, New: Range{"", 0, 0}, Lines: []string{"-old", "\\ No newline at end of file"}},
	}
	if got := slices.Collect(Hunks(diff)); !reflect.DeepEqual(got, want) {
		t.Fatalf("hunks = %+v, want %+v", got, want)
	}
}

// Reject implementations that trim only ASCII whitespace, match prefixes
// anywhere in the line, check only the first prefix, or strip a diff marker.
func TestSubstantive(t *testing.T) {
	comments := []string{"//", "#"}
	for _, tt := range []struct {
		name     string
		text     string
		comments []string
		want     bool
	}{
		{"Unicode-indented comment", "\u00a0// note", comments, false},
		{"Unicode whitespace only", "\u00a0", comments, false},
		{"inline comment", "retries = 8 # note", comments, true},
		{"second prefix", "  # note", comments, false},
		{"leading minus is content", "-// x", comments, true},
		{"empty text", "", comments, false},
		{"no prefixes", "retries = 8", nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Substantive(tt.text, tt.comments); got != tt.want {
				t.Errorf("Substantive(%q, %q) = %t, want %t", tt.text, tt.comments, got, tt.want)
			}
		})
	}
}
