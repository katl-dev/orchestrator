package mainci

import (
	"context"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type noDetails struct{}

func (noDetails) WriteInterruptedJobs(context.Context, *strings.Builder, []github.Job, int) {}

// Rejects filing again for a run already filed, even once its issue closed, or
// for a job with an open issue, and reusing a closed issue for a later run.
func TestInterruptionReusesItsCause(t *testing.T) {
	r := &repo{filed: map[string]github.Issue{}}
	interrupted := func(job int64) int {
		t.Helper()
		n, err := Interruption(t.Context(), r, noDetails{}, 70, "", []github.Job{{ID: job, Name: "Checks"}})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	first := interrupted(1)
	if got := interrupted(2); got != first {
		t.Fatalf("a later run while the issue is open caused #%d, want #%d", got, first)
	}
	r.close()
	if got := interrupted(1); got != first {
		t.Fatalf("the filed run caused #%d once closed, want #%d", got, first)
	}
	if got := interrupted(2); got == first || len(r.made) != 2 {
		t.Fatalf("a later run after closure caused #%d, filed %v, want a new issue", got, r.made)
	}
}
