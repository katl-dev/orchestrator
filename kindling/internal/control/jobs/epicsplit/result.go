package epicsplit

import (
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// groupedEpic stores a grouping, or why there is none, on the request it
// answers if that is still the active one.
type groupedEpic struct {
	request issue.EpicSplit
	rec     ledger.Attempt
	groups  []issues.SplitGroup
	plan    issues.SplitPlan
}

func (r groupedEpic) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	// The home may have closed and resync archived the request while the
	// Designer ran.
	active := d.EpicSplit
	if !active.BelongsTo(r.request.Source, r.request.Batch) || active.Key != r.request.Key {
		return nil
	}
	if r.rec.Outcome == ledger.OutcomeDone && len(r.groups) > 0 {
		active.Groups, active.Plan = r.groups, r.plan
	} else {
		active.Failure = "Epic grouping refused: " + r.rec.Detail
	}
	return nil
}
