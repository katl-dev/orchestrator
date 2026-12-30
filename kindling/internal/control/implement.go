package control

import (
	"context"
	"log/slog"

	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// implementJob implements the issue, or fixes what CI or the review reported on
// the PR head.
type implementJob struct {
	cfg       func() *config.Config
	base      func() string
	canResume func(profile string) bool
	log       *slog.Logger
	author    *author.Author
	git       interface {
		Head(ctx context.Context, work string) (string, error)
	}
	text interface {
		implementBrief(ctx context.Context, o issue.Snapshot, fix *issue.Fix) (string, error)
		investigateBrief(ctx context.Context, o issue.Snapshot, fix *issue.Fix, profile string) (string, []int, error)
		PlanHistory(ctx context.Context, n int, plan *issue.Plan, head string) issue.PlanHistory
	}
}

// implementOrder is what the loop decided when it chose the author.
type implementOrder struct {
	fix         *issue.Fix // nil for fresh work
	freshAuthor bool       // the last author's session is not to be continued
}

func (j *implementJob) with(o implementOrder) jobs.Job { return &implementWork{j, o} }

type implementWork struct {
	*implementJob
	implementOrder
}

func (j implementWork) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	profile, resume := author.Choose(o.Ledger, o.AuthorRole(), j.cfg().Roles[o.AuthorRole()].Profiles, j.canResume)
	resuming := author.Resuming(c)
	if j.freshAuthor || o.Suspended != nil && !resuming {
		// The observation predates settlement of the suspended attempt.
		// Its earlier successful session is no longer safe to resume.
		resume = ""
	}
	base, expected := j.base(), o.BranchHead
	if j.fix != nil {
		base, expected = j.fix.Head, j.fix.Head
	} else {
		resume = "" // fresh work has nothing to continue
		if o.ApplyingPlan() && o.PR != nil {
			base, expected = o.PR.Head.SHA, o.PR.Head.SHA
		}
	}
	work, err := c.Checkout(ctx, base, false)
	if err != nil {
		return nil, err
	}
	d := author.Delivery{Work: work, Expected: expected, Profile: profile, Resume: resume}
	if !resuming {
		if err := j.brief(ctx, o, &d); err != nil {
			return nil, err
		}
	}
	var update issue.Update
	err = c.WithSlot(ctx, func(slot jobs.Slot) (err error) {
		update, err = j.author.Deliver(ctx, c, slot, o, d)
		return err
	})
	return update, err
}

func (j implementWork) brief(ctx context.Context, o issue.Snapshot, d *author.Delivery) (err error) {
	if o.Spike() {
		d.Brief, d.Dependants, err = j.text.investigateBrief(ctx, o, j.fix, d.Profile)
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
	d.Brief, err = j.text.implementBrief(ctx, o, j.fix)
	return err
}
