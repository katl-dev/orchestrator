package decide

import (
	"encoding/json"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Reject editing before a required rebase and treating an older stored
// approving review as having unsettled nits.
func TestNitPhaseRespectsRebaseAndLegacyReviews(t *testing.T) {
	o := lanePR(7)
	if act := step(o, decidetest.Limits); act.Kind != ActRebase {
		t.Fatalf("behind legacy review: %v", act)
	}
	o.Review.Nits.Status = issue.NitPending
	if act := step(o, decidetest.Limits); act.Kind != ActRebase {
		t.Fatalf("behind with nits: %v", act)
	}
	o.Behind = false
	if act := step(o, decidetest.Limits); act.Kind != ActNits {
		t.Fatalf("up to date with nits: %v", act)
	}
	var legacy issue.Review
	if err := json.Unmarshal([]byte(`{"head":"h","verdict":"approve"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	o.Review = &legacy
	if act := step(o, decidetest.Limits); act.Kind != ActMerge {
		t.Fatalf("up-to-date legacy review: %v", act)
	}

	o.Ledger.Attempts = []ledger.Attempt{decidetest.DoneRow(config.RoleFixer, decidetest.WithFrom("start"), decidetest.WithHead("h"), func(a *ledger.Attempt) { a.Nit = true })}
	o.GroupFailed = []github.Job{{Name: "merge group"}}
	if act := step(o, decidetest.Limits); act.Kind != ActImplement {
		t.Fatalf("merge-group failure on a nit head: %v", act)
	}
}
