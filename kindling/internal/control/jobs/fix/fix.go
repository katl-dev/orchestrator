// Package fix has the fixer make a design head that fails CI pass again, and
// delivers the result as the head's replacement. Which failures reach the
// fixer, how often, and how the delivery is pushed are not its decisions.
//
// It imports no other job, nothing of the loop and never control: only
// control/jobs, control/author and packages that import no part of the loop.
package fix

import (
	"context"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Job is the fix of a head that fails CI. A repeat after a lost push finds the
// branch moved and fails the lease; the ledger then lacks the fixer's attempt,
// which only costs the attempt limit one spare.
type Job struct {
	mechanic *author.Mechanic
	git      tree
	text     issueText
}

// tree is the Git that the fix writes.
type tree interface {
	Amend(ctx context.Context, dir string) (string, error)
	Outside(ctx context.Context, dir string, patterns []string) ([]string, error)
}

// issueText is what the fix takes from the loop's view of the issue and the
// tracker.
type issueText interface {
	CheckFixBrief(ctx context.Context, o issue.Snapshot, failure string) (string, error)
	CIExcerpt(ctx context.Context, id int64) string
	WriteInterruptedJobs(ctx context.Context, b *strings.Builder, jobs []github.Job, limit int)
}

// New returns the fix.
func New(mechanic *author.Mechanic, git tree, text issueText) *Job {
	return &Job{mechanic: mechanic, git: git, text: text}
}

// Order is what the loop decided when it chose the fixer.
type Order struct{ Fix issue.Fix }

// With returns the fix on o's terms.
func (j *Job) With(o Order) jobs.Job { return ordered{j, o} }

type ordered struct {
	*Job
	Order
}

// Run has the fixer work on the order's head until it passes the checks.
func (j ordered) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	head := j.Fix.Head
	work, err := c.Checkout(ctx, head, false)
	if err != nil {
		return nil, err
	}
	unloadable, err := work.Prepare(ctx)
	if err != nil {
		return nil, err
	}
	// A base move can hide the jobs that prompted the fix. Use their original
	// brief when the suspended job left one, including for a fresh session.
	var brief string
	if !c.Resume(issue.BriefState, &brief) || brief == "" {
		if brief, err = j.brief(ctx, o, unloadable); err != nil {
			return nil, err
		}
	}
	c.Save(issue.BriefState, brief)

	var rec ledger.Attempt
	var drafts []issue.Draft
	err = c.WithSlot(ctx, func(slot jobs.Slot) error {
		var err error
		rec, drafts, err = j.mechanic.Attempt(ctx, slot, o, work, author.Task{
			Role:  config.RoleFixer,
			From:  head,
			Brief: brief,
			Check: func() (bool, string, error) {
				if report, err := author.OutsidePaths(ctx, j.git, j.mechanic.Config(), work.Dir(), o.AuthorRole()); err != nil || report != "" {
					return false, report, err
				}
				return work.Check(ctx, nil, true)
			},
		})
		return err
	})
	if rec.Started.IsZero() {
		return nil, err // no slot, so no attempt
	}
	if err == nil && rec.Outcome == ledger.OutcomeDone {
		// The fix belongs to the head's commit, whose message the merge takes.
		var fixed string
		if fixed, err = j.git.Amend(jobs.HardContext(ctx), work.Dir()); err == nil && fixed == head {
			rec.Outcome, rec.Detail = ledger.OutcomeNoChanges, "reported done without changing any file"
		} else if err == nil {
			rec.Head = fixed
			return issue.Delivery{Batch: []ledger.Attempt{rec}, Expected: head, Drafts: drafts}, nil
		}
	}
	if err != nil {
		if jobs.Stopping(ctx, err) {
			return nil, err
		}
		rec.Outcome, rec.Detail = ledger.OutcomeFailed, err.Error()
	}
	return issue.Completed{rec}, err
}
