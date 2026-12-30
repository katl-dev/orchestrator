package control

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func TestStageWriteFailureDoesNotPreventMerge(t *testing.T) {
	f := newFixture(t)
	f.approvedPR(write(t, "docs/a.md"))
	f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/70/labels" })
	f.must()
	if st := f.state(); st.FailOn != "" || !githubtest.MergeRequested(st) {
		t.Fatalf("writes: %v", st.Writes)
	}
}
