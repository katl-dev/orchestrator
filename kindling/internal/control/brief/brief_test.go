package brief_test

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
)

// Rejects a layout that follows the order of the calls instead of the issue,
// task, files and records, that doubles or loses the blank line between blocks,
// or that leaves a gap or a bare heading where something was empty.
func TestTurnLaysOutABrief(t *testing.T) {
	b := brief.New("# Issue #1: a\n\nbody\n")
	b.Section("Records")
	b.Text("\nfirst\n\n")
	b.Text("%s", "")
	b.List(nil)
	b.Subsection("Part %d", 1)
	b.List([]string{"x", "y"})
	b.Task("Do %s.\n", "it")
	b.Task("%s", "\n")
	b.File("diff.patch", "DIFF", "is the change.")
	b.Issue("## Comments")

	text, files := b.Turn()

	const want = "# Issue #1: a\n\nbody\n\n## Comments\n\n# Task\n\nDo it.\n\n## Attached files\n\n/launch/diff.patch is the change.\n\n## Records\n\nfirst\n\n### Part 1\n\n- x\n- y\n"
	if text != want {
		t.Errorf("brief = %q, want %q", text, want)
	}
	if len(files) != 1 || files["diff.patch"] != "DIFF" {
		t.Errorf("files = %v", files)
	}
}

// Rejects a brief of no issue that starts with a blank block, or names files it
// does not attach.
func TestTurnOfNoIssue(t *testing.T) {
	b := brief.New("")
	b.Task("Do it.")

	if text, _ := b.Turn(); text != "# Task\n\nDo it.\n" {
		t.Errorf("brief = %q", text)
	}
}
