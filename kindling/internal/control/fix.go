package control

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// fixJob has the fixer make a design head that fails CI pass again, and
// pushes the result as the head's replacement. A repeat after a lost push finds
// the branch moved and fails the lease; the ledger then lacks the fixer's
// attempt, which only costs the attempt limit one spare.
type fixJob struct {
	mechanic *mechanic
	git      interface {
		Amend(ctx context.Context, dir string) (string, error)
	}
	text interface {
		checkFixBrief(ctx context.Context, o issue.Snapshot, failure string) (string, error)
		ciExcerpt(ctx context.Context, id int64) string
		writeInterruptedJobs(ctx context.Context, b *strings.Builder, jobs []github.Job, limit int)
		outsidePaths(ctx context.Context, work, role string) (string, error)
	}
}

// fixOrder is what the loop decided when it chose the fixer.
type fixOrder struct{ fix fixInput }

func (j *fixJob) with(o fixOrder) modelJob { return &fixWork{j, o} }

type fixWork struct {
	*fixJob
	fixOrder
}

func (j fixWork) run(ctx context.Context, c jobContext, o issue.Snapshot) (issue.Update, error) {
	head := j.fix.head
	work, err := c.checkout(ctx, head, false)
	if err != nil {
		return nil, err
	}
	unloadable, err := work.prepare(ctx)
	if err != nil {
		return nil, err
	}
	// A base move can hide the jobs that prompted the fix. Use their original
	// brief when the suspended job left one, including for a fresh session.
	var brief string
	if !c.resume(briefState, &brief) || brief == "" {
		if brief, err = j.brief(ctx, o, unloadable); err != nil {
			return nil, err
		}
	}
	c.save(briefState, brief)

	var rec issue.Attempt
	var drafts []issue.Draft
	err = c.withSlot(ctx, func(slot jobSlot) error {
		var err error
		rec, drafts, err = j.mechanic.attempt(ctx, slot, o, work, mechanicalTask{
			role: config.RoleFixer, from: head, brief: brief,
			check: func() (bool, string, error) {
				if report, err := j.text.outsidePaths(ctx, work.dir(), o.AuthorRole()); err != nil || report != "" {
					return false, report, err
				}
				return work.check(ctx, nil, true)
			},
		})
		return err
	})
	if rec.Started.IsZero() {
		return nil, err // no slot, so no attempt
	}
	if err == nil && rec.Outcome == issue.OutcomeDone {
		// The fix belongs to the head's commit, whose message the merge takes.
		var fixed string
		if fixed, err = j.git.Amend(ctx, work.dir()); err == nil && fixed == head {
			rec.Outcome, rec.Detail = issue.OutcomeNoChanges, "reported done without changing any file"
		} else if err == nil {
			rec.Head = fixed
			return issue.Delivery{Batch: []issue.Attempt{rec}, Expected: head, Drafts: drafts}, nil
		}
	}
	if err != nil {
		if stopping(ctx, err) {
			return nil, err
		}
		rec.Outcome, rec.Detail = issue.OutcomeFailed, err.Error()
	}
	return issue.Completed{rec}, err
}

func (j fixWork) brief(ctx context.Context, o issue.Snapshot, unloadable string) (string, error) {
	var failures strings.Builder
	if j.fix.group {
		failures.WriteString(mergeGroupEvidence + "\n\n")
	}
	for _, job := range j.fix.ci {
		fmt.Fprintf(&failures, "### %s: %s\n\n%s\n\n", job.Name, job.Conclusion, j.text.ciExcerpt(ctx, job.ID))
	}
	j.text.writeInterruptedJobs(ctx, &failures, j.fix.interrupted, math.MaxInt)
	if unloadable != "" {
		failures.WriteString(unloadable + "\n\n")
	}
	return j.text.checkFixBrief(ctx, o, failures.String())
}
