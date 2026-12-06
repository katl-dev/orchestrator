package control

import (
	"context"
	"strings"
	"testing"
)

func TestCommitMessage(t *testing.T) {
	long := strings.Repeat("word ", 40)
	got, err := commitMessage(context.Background(), "Add the agent\npackage", long+"\n\nSecond paragraph.", 6)
	if err != nil {
		t.Fatal(err)
	}
	paras := strings.Split(strings.TrimSuffix(got, "\n"), "\n\n")
	if len(paras) != 4 {
		t.Fatalf("want subject, two body paragraphs and the reference, got %q", got)
	}
	// A subject the agent broke over lines is one line; the trailer stays
	// its own paragraph rather than being wrapped into the body.
	if paras[0] != "Add the agent package" || paras[2] != "Second paragraph." || paras[3] != "Refs #6" {
		t.Errorf("got %q", got)
	}
	for _, line := range strings.Split(paras[1], "\n") {
		if len(line) > 72 {
			t.Errorf("line of %d columns: %q", len(line), line)
		}
	}
	if strings.Join(strings.Fields(paras[1]), " ") != strings.TrimSpace(long) {
		t.Errorf("wrapping changed the words: %q", paras[1])
	}
}

func TestSquashMessage(t *testing.T) {
	tests := []struct {
		name, head, title, message string
	}{
		{
			name:    "the issue reference becomes a closing one",
			head:    "Add the agent package\n\nWhy it exists.\n\nRefs #6\n",
			title:   "Add the agent package (#52)",
			message: "Why it exists.\n\nCloses #6",
		},
		{
			name:    "a subject alone",
			head:    "Add the agent package\n\nRefs #6\n",
			title:   "Add the agent package (#52)",
			message: "Closes #6",
		},
		{
			// Only kindling's trailer for this issue is replaced.
			name:    "a reference to another issue stays",
			head:    "Fix it\n\nSee #5.\n\nRefs #6",
			title:   "Fix it (#52)",
			message: "See #5.\n\nCloses #6",
		},
	}
	for _, tt := range tests {
		title, message := squashMessage(tt.head, 6, 52, true)
		if title != tt.title || message != tt.message {
			t.Errorf("%s: got %q, %q", tt.name, title, message)
		}
	}
}

// Wrong implementation: a design's squash message that closes the issue, which
// would close it before its drafts are filed.
func TestSquashMessageThatDoesNotClose(t *testing.T) {
	title, message := squashMessage("Add the design\n\nWhy.\n\nRefs #7\n", 7, 70, false)
	if title != "Add the design (#70)" || message != "Why.\n\nRefs #7" || strings.Contains(message, "Closes") {
		t.Errorf("got %q, %q", title, message)
	}
}
