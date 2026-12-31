package filing_test

import (
	"errors"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// A replacement closure supplies no delivery evidence. A recorded wait
// follows successive last parts and blocks again when its endpoint reopens.
func TestDeliveryBlockerFollowsRecordedReplacementSuccessors(t *testing.T) {
	f := newFiling(t)
	f.edit(func(st *githubtest.State) {
		st.Add(github.Issue{Number: 11, State: "closed", StateReason: "not_planned"})
		st.Add(github.Issue{Number: 21, State: "closed", StateReason: "not_planned"})
		st.Add(github.Issue{Number: 31, State: "open"})
	})
	for source, parts := range map[int][]int{11: {20, 21}, 21: {30, 31}} {
		if err := f.store.Edit(source, func(d *issue.Document) {
			d.ReplacementBatch = &issue.ReplacementBatch{Done: true, Verified: parts}
		}); err != nil {
			t.Fatal(err)
		}
	}
	wait := ledger.DeliveryWait{Blocker: 11, CompletedOnly: true}
	assert := func(state, reason string, number int, refused bool) {
		t.Helper()
		f.edit(func(st *githubtest.State) {
			st.Update(31, func(i *github.Issue) { i.State, i.StateReason = state, reason })
		})
		got, err := f.filer.DeliveryBlocker(t.Context(), wait)
		var rejection filing.Refusal
		if got.Number != number || errors.As(err, &rejection) != refused || !refused && err != nil {
			t.Fatalf("%s %s: blocker #%d and %v, want #%d, refused %v", state, reason, got.Number, err, number, refused)
		}
	}
	assert("open", "", 31, false)
	assert("closed", "completed", 0, false)
	assert("open", "reopened", 31, false)
	assert("closed", "not_planned", 31, true)
}
