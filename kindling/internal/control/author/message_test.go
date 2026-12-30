package author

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
	if paras[0] != "Add the agent package" || paras[2] != "Second paragraph." || paras[3] != "Kindling-Refs: #6" {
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
