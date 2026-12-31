package obsolete_test

import (
	"errors"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/obsolete"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Rejects closing on an assessment that is unsure, or of another scope.
func TestCloseRefusesUnsureOrChangedSource(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*movedCloser)
		want error
	}{
		{name: "unsure", edit: func(h *movedCloser) { h.assessment.Outcome = issue.ClosureUnsure }},
		{
			name: "source changed",
			want: obsolete.SourceChanged,
			edit: func(h *movedCloser) {
				h.g.Edit(func(st *githubtest.State) { st.Issue.Body += "\nchanged" })
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMovedCloser(t)
			h.assessed(true)
			tc.edit(h)

			err := h.close()

			if _, ok := errors.AsType[filing.Refusal](err); !ok || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("Close = %v, want a refusal", err)
			}
			if st := h.g.State(); st.Issue.State != "open" || st.PR.State != "open" || !h.branchExists() || len(h.g.Created()) != 0 {
				t.Errorf("refusal did not preserve the work: %v", st.Writes)
			}
		})
	}
}
