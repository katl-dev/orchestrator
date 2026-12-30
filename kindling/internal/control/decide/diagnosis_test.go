package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject omitting a maintainer-only cause or classifying a harness failure
// as maintainer-only below the ceiling.
func TestOwnsPath(t *testing.T) {
	for _, tt := range []struct {
		cause string
		want  bool
	}{
		{ledger.CauseNeed, true},
		{ledger.CauseStopped, false},
		{ledger.CauseTriage, false},
		{ledger.CauseHarness, false},
		{ledger.CauseRefused, false},
		{ledger.CauseDelivery, false},
		{ledger.CauseBudget, false},
		{ledger.CauseSpend, true},
		{ledger.CauseCeiling, true},
		{ledger.CauseManual, false},
		{ledger.CauseParent, true},
		{ledger.CauseDrafts, false},
		{ledger.CauseSpike, false},
		{ledger.CauseUnassignedDrafts, true},
	} {
		if got := OwnsPath(tt.cause); got != tt.want {
			t.Errorf("ownsPath(%q) = %v, want %v", tt.cause, got, tt.want)
		}
	}
}

// The running build still refuses the filing until it contains the fix. Reject
// filing again on the old build.
func TestMergedIssueWaitsForTheRebuild(t *testing.T) {
	merged := githubtest.OpenPR("h1", false)
	merged.State, merged.Merged = "closed", true
	o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: merged}, NeedsBuild: &RebuildNeed{Blocker: 41, Merged: "new", Built: "old"}}
	if act := derive(o, decidetest.Limits); act.Kind != ActWait || act.Statement != nil {
		t.Errorf("next = %s (%s), want a wait for the newer build", act.Kind, act.Reason)
	}
}
