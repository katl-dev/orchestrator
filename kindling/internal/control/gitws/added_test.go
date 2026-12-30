package gitws_test

import (
	"maps"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
)

// The added lines are the new side of each hunk: an omitted count is one line,
// a count of 0 is none, and a renamed file is read under its new name. It
// rejects off-by-one ranges and reading the old side.
func TestAddedLines(t *testing.T) {
	diff := strings.Join([]string{
		"diff --git a/a.go b/a.go",
		"index 1..2 100644",
		"--- a/a.go",
		"+++ b/a.go",
		"@@ -3 +3 @@ func f() {",
		"-old",
		"+new",
		"@@ -7,2 +7,3 @@",
		"-x",
		"-y",
		"+++ b/not-a-file",
		"+q",
		"+r",
		"@@ -20,2 +22,0 @@",
		"-gone",
		"-gone",
		"diff --git a/old.go b/new.go",
		"similarity index 90%",
		"rename from old.go",
		"rename to new.go",
		"--- a/old.go",
		"+++ b/new.go",
		"@@ -1,5 +40,3 @@",
		"-a",
		"+b",
	}, "\n")

	want := map[string]map[int]bool{
		"a.go":   {3: true, 7: true, 8: true, 9: true},
		"new.go": {40: true, 41: true, 42: true},
	}
	got := gitws.AddedLines(diff)
	if !maps.EqualFunc(got, want, maps.Equal) {
		t.Errorf("added = %v, want %v", got, want)
	}
}
