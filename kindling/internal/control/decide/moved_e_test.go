package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Reject admitting designs without approval, including designs on own paths.
func TestDesignReviewGatesMerge(t *testing.T) {
	for _, tc := range []struct {
		name    string
		verdict string
		own     bool
		want    ActionKind
		inLane  bool
	}{
		{name: "unreviewed", want: ActReview},
		{name: "rejected", verdict: ledger.OutcomeChanges, want: ActImplement},
		{name: "decision to settle", verdict: ledger.OutcomeDesign, want: ActImplement},
		{name: "approved", verdict: ledger.OutcomeApprove, want: ActQueue, inLane: true},
		{name: "unreviewed on own paths", own: true, want: ActReview},
		{name: "approved on own paths", own: true, verdict: ledger.OutcomeApprove, want: ActAskMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := designPR(issue.CISuccess, decidetest.DesignDone("h1"))
			o.MergeQueue.On = true
			if tc.own {
				o.Own = []string{"kindling/README.md"}
			}
			if tc.verdict == "" {
				o.Review = nil
			} else {
				o.Review.Verdict = tc.verdict
				o.Ledger.Attempts = append(o.Ledger.Attempts, decidetest.ReviewRow(config.RoleDesignReviewer, tc.verdict, "h1"))
			}
			if entry, ok := LaneEntry(o); !ok || entry.InLane != tc.inLane {
				t.Errorf("lane = %+v, want in lane %t", entry, tc.inLane)
			}
			if act := deriveQueued(o, decidetest.Limits); act.Kind != tc.want {
				t.Errorf("derive = %v (%s), want %v", act.Kind, act.Reason, tc.want)
			}
		})
	}
}
