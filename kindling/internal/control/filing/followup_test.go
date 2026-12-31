package filing

import (
	"reflect"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
)

// A replay must preserve the first revision and exclusion for the same
// source and key. A different source can match the same issue and key.
func TestKeepsOriginalFiledReviewFollowUp(t *testing.T) {
	dir := t.TempDir()
	st := store.New(dir)
	if _, _, err := st.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	f := &Filer{store: st}
	const number = 100
	first := issue.FiledReviewFollowUp{
		SourcePR: 70,
		Key:      "review-finding-1",
		Origin:   issue.ReviewFollowUpOrigin{Head: "merged-head", Round: 1, Finding: 1, At: ledger.Location{Path: "lease.go", Line: 7}},
		Revision: Revision("Refresh the lease", "The runner polls again."),
	}
	if err := f.recordReviewFollowUp(number, first); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st = store.New(dir)
	t.Cleanup(func() { _ = st.Close() })
	if _, _, err := st.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Open("o/r"); err != nil {
		t.Fatal(err)
	}
	f = &Filer{store: st}
	replay := first
	replay.Exclusion, replay.Revision = "changed-revision", Revision("Edited", "Edited body.")
	if err := f.recordReviewFollowUp(number, replay); err != nil {
		t.Fatal(err)
	}
	match := replay
	match.SourcePR, match.Exclusion = 71, "matched-issue"
	if err := f.recordReviewFollowUp(number, match); err != nil {
		t.Fatal(err)
	}
	doc, err := st.Load(number)
	if err != nil || !reflect.DeepEqual(doc.FiledReviewFollowUps, []issue.FiledReviewFollowUp{first, match}) {
		t.Fatalf("stored review follow-ups = %+v, %v", doc.FiledReviewFollowUps, err)
	}
}
