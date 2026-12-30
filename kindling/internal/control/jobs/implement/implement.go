// Package implement has the issue's author write its change, or fix what CI or
// the review reported on the pull request's head. When the author runs and how
// the delivery is pushed are not its decisions.
//
// It imports no other job, nothing of the loop and never control: only
// control/jobs, control/author and packages that import no part of the loop.
package implement

import (
	"context"
	"log/slog"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
)

// Job is the author's work on an issue.
type Job struct {
	cfg       func() *config.Config
	base      func() string
	canResume func(profile string) bool
	log       *slog.Logger
	author    *author.Author
	git       tree
	text      issueText
}

// tree is the Git that the job reads.
type tree interface {
	Head(ctx context.Context, work string) (string, error)
}

// issueText is what the briefs take from the loop's view of the issue and the
// tracker.
type issueText interface {
	ImplementBrief(ctx context.Context, o issue.Snapshot, fix *issue.Fix) (string, error)
	InvestigateBrief(ctx context.Context, o issue.Snapshot, fix *issue.Fix, profile string) (string, []int, error)
	PlanHistory(ctx context.Context, n int, plan *issue.Plan, head string) issue.PlanHistory
}

// New returns the job. base names the ref that fresh work starts from.
func New(
	cfg func() *config.Config, base func() string, canResume func(profile string) bool, log *slog.Logger,
	author *author.Author, git tree, text issueText,
) *Job {
	return &Job{cfg: cfg, base: base, canResume: canResume, log: log, author: author, git: git, text: text}
}

// Order is what the loop decided when it chose the author.
type Order struct {
	Fix         *issue.Fix // nil for fresh work
	FreshAuthor bool       // the last author's session is not to be continued
}

// With returns the job on o's terms.
func (j *Job) With(o Order) jobs.Job { return ordered{j, o} }

type ordered struct {
	*Job
	Order
}

// Run has the author deliver the order's change.
func (j ordered) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	profile, resume := author.Choose(o.Ledger, o.AuthorRole(), j.cfg().Roles[o.AuthorRole()].Profiles, j.canResume)
	resuming := author.Resuming(c)
	if j.FreshAuthor || o.Suspended != nil && !resuming {
		// The observation predates settlement of the suspended attempt.
		// Its earlier successful session is no longer safe to resume.
		resume = ""
	}
	base, expected := j.base(), o.BranchHead
	if j.Fix != nil {
		base, expected = j.Fix.Head, j.Fix.Head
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
