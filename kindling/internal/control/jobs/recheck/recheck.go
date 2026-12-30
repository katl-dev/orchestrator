// Package recheck asks a cheap model whether the review of a head still holds
// for the head a mechanical rebase made from it, by comparing the change as
// reviewed with the change now. Whether a head is rechecked, and what a review
// that does not hold leads to, are not its decisions.
package recheck

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Job is the rechecker. A review that holds is carried over with the attempt in
// the same update. Otherwise the ledger records why and the head gets a full
// review.
type Job struct {
	base   func() string
	judges judges.Chooser
	git    differ
	text   issueText
}

// differ is the Git that the rechecker reads.
type differ interface {
	Git(ctx context.Context, dir string, stdin []byte, args ...string) (string, error)
	Diff(ctx context.Context, dir, base string) (string, error)
	Interdiff(ctx context.Context, dir, base, reviewed, head string) (string, error)
}

type issueText interface {
	IssueText(ctx context.Context, o issue.Snapshot) (string, error)
}

// New returns the rechecker. base names the ref a change is compared against.
func New(base func() string, chooser judges.Chooser, git differ, text issueText) *Job {
	return &Job{base: base, judges: chooser, git: git, text: text}
}

// Run judges whether the review holds for the head of o's pull request.
func (j *Job) Run(ctx context.Context, c jobs.Context, o issue.Snapshot) (issue.Update, error) {
	head, reviewed := o.PR.Head.SHA, o.Review.Head
	profile, err := j.judges.Profile(o, config.RoleRechecker, o.Ledger.LastProfile(config.RoleRechecker))
	if err != nil {
		return nil, err
	}
	started := time.Now()
	work, err := c.Open(ctx, head)
	if err != nil {
		return nil, err
	}
	current, err := j.git.Diff(ctx, work.Dir(), j.base())
	if err != nil {
		return nil, err
	}
	rec := ledger.Attempt{Role: config.RoleRechecker, Profile: profile, Head: head, EnvID: work.EnvID(), Started: started, PlanStarted: o.PlanScope()}
	before, err := j.git.Git(ctx, work.Dir(), nil, "diff", j.base()+"..."+reviewed)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Without the reviewed change there is nothing to compare: review in full.
		rec.Outcome, rec.Detail = ledger.OutcomeFailed, "reviewed head unavailable: "+err.Error()
		return issue.Completed{rec}, nil
	}
	changes, err := j.git.Interdiff(ctx, work.Dir(), j.base(), reviewed, head)
	if err != nil {
		return nil, err
	}
	if changes == "" {
		if o.ReplacesRole(config.RoleReviewer) {
			rec.Purpose = ledger.PurposeCeilingRecovery
		}
		// Nothing differs between the reviewed change and the rebased one, so
		// there is nothing for a model to judge.
		rec.Outcome, rec.Detail = ledger.OutcomeHolds, "No model was asked: the interdiff was empty."
	} else {
		brief, err := j.brief(ctx, o)
		if err != nil {
			return nil, err
		}
		files := map[string]string{"reviewed.patch": before, "current.patch": current, "interdiff.patch": changes}
		err = c.WithSlot(ctx, func(slot jobs.Slot) error {
			return ask(ctx, slot, work, &rec, jobs.Turn{Text: brief, Files: files})
		})
		if err != nil {
			return nil, err
		}
	}
	if rec.Outcome != ledger.OutcomeHolds {
		return issue.Completed{rec}, nil
	}
	// CarryReview copies the source review, so the family relation of this
	// head's author goes on the copy, not on the original review.
	src := *o.Review
	finding := fmt.Sprintf("`%s` found that kindling's rebase onto the base kept the change.", rec.Profile)
	if changes == "" {
		finding = "The interdiff was empty, so kindling's rebase onto the base kept the change."
	} else {
		src.Family, src.Author = j.judges.Relation(o.Ledger.Writer(head), rec.Profile)
	}
	note := fmt.Sprintf("%s %s", finding, rec.Detail)
	return carried{pr: o.PR.Number, source: src, head: head, note: note, rec: rec}, nil
}

// carried stores a rechecker's attempt with the review it carries to the head.
// As with the review job, publication uses the stored marker to recover a comment
// whose create response was lost.
//
// Deliberate duplication: carried in control's carry_test.go stores the same.
// Join them if those tests can run the rechecker.
type carried struct {
	pr     int
	source issue.Review
	head   string
	note   string
	rec    ledger.Attempt
}

func (r carried) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	d.CarryReview(issue.PushReview{PR: r.pr, Source: r.source, Note: r.note}, r.head, issue.KeyMarker(issue.KindReview, ledger.TimeKey(r.rec.Started)))
	return nil
}

// ask runs the rechecker's turn and reads its verdict into rec.
func ask(ctx context.Context, slot jobs.Slot, w jobs.Work, rec *ledger.Attempt, t jobs.Turn) error {
	run, err := slot.Ask(ctx, w, rec, t)
	if err != nil {
		return err
	}
	rec.Outcome, rec.Detail = run.Outcome, run.Detail
	if run.Outcome == "" {
		var result verdict
		if err := json.Unmarshal(run.Result, &result); err != nil {
			rec.Outcome, rec.Detail = ledger.OutcomeFailed, "result does not match the schema: "+err.Error()
		} else {
			rec.Outcome, rec.Detail = result.Verdict, result.Summary
		}
	}
	return nil
}
