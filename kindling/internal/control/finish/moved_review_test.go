package finish_test

import (
	"context"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// provenanceFiler records whether the filing's verification records follow-ups.
type provenanceFiler struct {
	recorded []issue.Draft
}

func (f *provenanceFiler) File(_ context.Context, _, _ int, _ string, _ []issue.Draft, hooks ...filing.Hooks) ([]filing.Standing, error) {
	for _, h := range hooks {
		if err := h.Verify(nil); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (f *provenanceFiler) RecordFollowUps(_, _ int, drafts []issue.Draft, _ []filing.Standing) error {
	f.recorded = drafts
	return nil
}

// Rejects filing a merged review's follow-ups without recording where they came
// from.
func TestMergedReviewDraftsAreRecorded(t *testing.T) {
	f := newFixture(t, &githubtest.State{})
	recorder := &provenanceFiler{}
	f.done.Filer = recorder
	o := delivered()
	o.PR = &github.PR{Number: 70, State: "closed", Merged: true}
	o.PR.Head.SHA = "merged-head"
	o.Reviews = []issue.Review{{
		Head: "merged-head",
		Findings: []issue.Finding{{
			Location: ledger.Location{Path: "a.go", Line: 1},
			Severity: issue.SeverityFollowUp,
			Draft:    &issue.Draft{Key: "review-finding-1", Title: "Expire leases"},
		}},
	}}

	if _, err := f.done.Merged(t.Context(), o); err != nil {
		t.Fatal(err)
	}

	if len(recorder.recorded) != 1 || recorder.recorded[0].ReviewOrigin == nil {
		t.Errorf("recorded = %+v, want the review's draft with its origin", recorder.recorded)
	}
}
