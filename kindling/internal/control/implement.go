package control

import (
	"context"
	"log/slog"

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
	author    *author
	git       interface {
		Head(ctx context.Context, work string) (string, error)
	}
	text interface {
		implementBrief(ctx context.Context, o observed, fix *fixInput) (string, error)
		investigateBrief(ctx context.Context, o observed, fix *fixInput, profile string) (string, []int, error)
		planHistory(ctx context.Context, n int, plan *issue.Plan, head string) planHistory
	}
}

// implementOrder is what the loop decided when it chose the author.
type implementOrder struct {
	fix         *fixInput // nil for fresh work
	freshAuthor bool      // the last author's session is not to be continued
}

func (j *implementJob) with(o implementOrder) modelJob { return &implementWork{j, o} }

type implementWork struct {
	*implementJob
	implementOrder
}

func (j implementWork) run(ctx context.Context, c jobContext, o observed) (issue.Update, error) {
	profile, resume := chooseAuthor(o.ledger, o.authorRole(), j.cfg().Roles[o.authorRole()].Profiles, j.canResume)
	_, resuming := resumedDelivery(c)
	if j.freshAuthor || o.suspended != nil && !resuming {
		// The observation predates settlement of the suspended attempt.
		// Its earlier successful session is no longer safe to resume.
		resume = ""
	}
	base, expected := j.base(), o.branchHead
	if j.fix != nil {
		base, expected = j.fix.head, j.fix.head
	} else {
		resume = "" // fresh work has nothing to continue
		if o.applyingPlan() && o.pr != nil {
			base, expected = o.pr.Head.SHA, o.pr.Head.SHA
		}
	}
	work, err := c.checkout(ctx, base, false)
	if err != nil {
		return nil, err
	}
	d := delivery{work: work, expected: expected, profile: profile, resume: resume}
	if !resuming {
		if err := j.brief(ctx, o, &d); err != nil {
			return nil, err
		}
	}
	var update issue.Update
	err = c.withSlot(ctx, func(slot jobSlot) (err error) {
		update, err = j.author.deliver(ctx, c, slot, o, d)
		return err
	})
	return update, err
}

func (j implementWork) brief(ctx context.Context, o observed, d *delivery) (err error) {
	if o.spike() {
		d.brief, d.dependants, err = j.text.investigateBrief(ctx, o, j.fix, d.profile)
		return err
	}
	if o.plan != nil && o.plan.Base != "" {
		head, err := j.git.Head(ctx, d.work.dir())
		if err != nil {
			j.log.Warn("read checkout head for plan history", "issue", o.issue.Number, "base", o.plan.Base, "err", err)
		} else {
			o.planHistory = j.text.planHistory(ctx, o.issue.Number, o.plan, head)
		}
	}
	d.brief, err = j.text.implementBrief(ctx, o, j.fix)
	return err
}
