package implement

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// brief sets d's brief: the investigator's for a spike, else the author's, with
// the plan's history as the checkout's head sees it.
func (j ordered) brief(ctx context.Context, o issue.Snapshot, d *author.Delivery) (err error) {
	if o.Spike() {
		d.Brief, d.Dependants, err = j.text.InvestigateBrief(ctx, o, j.Fix, d.Profile)
		return err
	}
	if o.Plan != nil && o.Plan.Base != "" {
		head, err := j.git.Head(ctx, d.Work.Dir())
		if err != nil {
			j.log.Warn("read checkout head for plan history", "issue", o.Issue.Number, "base", o.Plan.Base, "err", err)
		} else {
			o.PlanHistory = j.text.PlanHistory(ctx, o.Issue.Number, o.Plan, head)
		}
	}
	d.Brief, err = j.text.ImplementBrief(ctx, o, j.Fix)
	return err
}
