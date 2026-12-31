package decide

import (
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/lane"
)

// LaneEntry is o's place in the merge order, false without an open pull request.
// The lane holds the owned pull requests that are approved, do not conflict
// and whose CI has not failed, pending included. It leaves out pull requests
// waiting on their issue's open prerequisites or a merge-group interruption.
func LaneEntry(o Facts) (lane.Entry, bool) {
	if o.PR == nil || o.PR.State != "open" || o.PR.Merged {
		return lane.Entry{}, false
	}
	owned := o.Owned() && !o.WaitsOnBlockers() && o.WaitForInterruption == 0
	resolvingScope := o.Ledger.ScopeDiagnosis() != nil && o.Ledger.CeilingRemainder() == nil
	return lane.Entry{
		PR:     o.PR.Number,
		Owned:  owned,
		InLane: owned && !resolvingScope && !o.ReplacementPending && !o.ReplacementDone && !o.Conflict && o.CI != issue.CIFailure && o.Approved(),
		Behind: o.Behind,
	}, true
}
