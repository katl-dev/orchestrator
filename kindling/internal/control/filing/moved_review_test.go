package filing_test

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// Provenance follows the draft's review origin, not its key. An author's draft
// may hold a key that looks like a review's.
func TestOnlyReviewDraftsGetReviewProvenance(t *testing.T) {
	f := newFiling(t)
	author, review := filingtest.LeaseDraft(), filingtest.TableDraft()
	author.Key, review.Key = "review-finding-1", "review-finding-1-2"
	review.ReviewOrigin = &issue.ReviewFollowUpOrigin{Head: "h", Round: 1, Finding: 1}
	drafts := []issue.Draft{author, review}

	stood, err := f.filer.File(t.Context(), 70, 7, note, drafts, filing.Hooks{Verify: func(stood []filing.Standing) error {
		return f.filer.RecordFollowUps(7, 70, drafts, stood)
	}})
	if err != nil {
		t.Fatal(err)
	}

	load := func(n int) []issue.FiledReviewFollowUp {
		doc, err := f.store.Load(n)
		if err != nil {
			t.Fatal(err)
		}
		return doc.FiledReviewFollowUps
	}
	if got := load(stood[0].Issue.Number); len(got) != 0 {
		t.Errorf("the author's draft got review provenance: %+v", got)
	}
	got := load(stood[1].Issue.Number)
	if len(got) != 1 || got[0].Key != "review-finding-1-2" || got[0].Origin.Finding != 1 || got[0].Exclusion != "" {
		t.Errorf("provenance = %+v, want the renamed review draft's", got)
	}
	origin, err := issue.OriginOf(stood[1].Issue, f.trusts)
	if err != nil || origin == nil || origin.Key != "review-finding-1-2" {
		t.Errorf("origin = %+v, %v; want the generated key", origin, err)
	}
}
