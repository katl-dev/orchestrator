package review_test

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/review/internal/testgit"
)

// Reject additions-only checks, content-blind path diffs, and rename-aware
// patches that hide the old and new paths of a move.
func TestSubstantiveChangedPaths(t *testing.T) {
	write, remove, commit, git := testgit.New(t)
	write("deletion.go", "package example\nvar obsolete = true\n")
	write("removed.go", "package example\nvar removed = true\n")
	write("comments.go", "package example\n\t// Before\n")
	write("blanks.go", "package example\n\n")
	write("defaults.toml", "retries = 8 # Default policy\n")
	write("comment.toml", "  # Old description\n")
	const moved = "package example\nvar moved = true\n"
	write("before.go", moved)
	source := commit()
	write("deletion.go", "package example\n")
	remove("removed.go")
	write("comments.go", "package example\n\t// After\n")
	write("blanks.go", "package example\n \t\n")
	write("defaults.toml", "retries = 7 # Default policy\n")
	write("comment.toml", "  # New description\n")
	remove("before.go")
	write("after.go", moved)
	write("ignored_test.go", moved)
	write("docs/example.go", moved)
	head := commit()

	got, err := review.SubstantiveChangedPaths(git, source, head, classify, []string{"//", "#"})
	want := []string{"after.go", "before.go", "defaults.toml", "deletion.go", "removed.go"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("substantive paths = %q, %v, want %q", got, err, want)
	}
}
