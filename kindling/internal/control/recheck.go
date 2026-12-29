package control

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// recheckJob asks a cheap model whether the review of a head still holds for
// the head a mechanical rebase made from it, by comparing the change as
// reviewed with the change now. A review that holds is carried over with the
// attempt in the same update. Otherwise the ledger records why and the head
// gets a full review.
type recheckJob struct {
	base   func() string
	judges judges
	git    interface {
		Git(ctx context.Context, dir string, stdin []byte, args ...string) (string, error)
		Diff(ctx context.Context, dir, base string) (string, error)
		Interdiff(ctx context.Context, dir, base, reviewed, head string) (string, error)
	}
	text interface {
		recheckBrief(ctx context.Context, o observed) (string, error)
	}
}

func (j *recheckJob) run(ctx context.Context, c jobContext, o observed) (jobUpdate, error) {
	head, reviewed := o.pr.Head.SHA, o.review.Head
	profile, err := j.judges.profile(o, config.RoleRechecker, o.ledger.lastProfile(config.RoleRechecker))
	if err != nil {
		return nil, err
	}
	started := time.Now()
	work, err := c.open(ctx, head)
	if err != nil {
		return nil, err
	}
	current, err := j.git.Diff(ctx, work.dir(), j.base())
	if err != nil {
		return nil, err
	}
	rec := Attempt{Role: config.RoleRechecker, Profile: profile, Head: head, EnvID: work.envID(), Started: started, PlanStarted: o.planScope()}
	before, err := j.git.Git(ctx, work.dir(), nil, "diff", j.base()+"..."+reviewed)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Without the reviewed change there is nothing to compare: review in full.
		rec.Outcome, rec.Detail = outcomeFailed, "reviewed head unavailable: "+err.Error()
		return completed{rec}, nil
	}
	changes, err := j.git.Interdiff(ctx, work.dir(), j.base(), reviewed, head)
	if err != nil {
		return nil, err
	}
	if changes == "" {
		if o.replacesRole(config.RoleReviewer) {
			rec.Purpose = purposeCeilingRecovery
		}
		// Nothing differs between the reviewed change and the rebased one, so
		// there is nothing for a model to judge.
		rec.Outcome, rec.Detail = outcomeHolds, "No model was asked: the interdiff was empty."
	} else {
		brief, err := j.text.recheckBrief(ctx, o)
		if err != nil {
			return nil, err
		}
		files := map[string]string{"reviewed.patch": before, "current.patch": current, "interdiff.patch": changes}
		err = c.withSlot(ctx, func(slot jobSlot) error {
			return askRecheck(ctx, slot, work, &rec, jobTurn{text: brief, files: files})
		})
		if err != nil {
			return nil, err
		}
	}
	if rec.Outcome != outcomeHolds {
		return completed{rec}, nil
	}
	// carryReview copies the source review, so the family relation of this
	// head's author goes on the copy, not on the original review.
	src := *o.review
	finding := fmt.Sprintf("`%s` found that kindling's rebase onto the base kept the change.", rec.Profile)
	if changes == "" {
		finding = "The interdiff was empty, so kindling's rebase onto the base kept the change."
	} else {
		src.Family, src.Author = j.judges.relation(o.ledger.writer(head), rec.Profile)
	}
	note := fmt.Sprintf("%s %s", finding, rec.Detail)
	return recordedCarry{pr: o.pr.Number, source: src, head: head, note: note, rec: rec}, nil
}

// recordedCarry stores a rechecker's attempt with the review it carries to the head.
// As with recordedReview, publication uses the stored marker to recover a comment
// whose create response was lost.
type recordedCarry struct {
	pr     int
	source Review
	head   string
	note   string
	rec    Attempt
}

func (r recordedCarry) apply(n int, d *issueDocument) error {
	d.completeAttempt(n, r.rec)
	d.carryReview(pushReview{PR: r.pr, Source: r.source, Note: r.note}, r.head, keyMarker(kindReview, timeKey(r.rec.Started)))
	return nil
}

func askRecheck(ctx context.Context, slot jobSlot, w workTree, rec *Attempt, t jobTurn) error {
	run, err := slot.ask(ctx, w, rec, t)
	if err != nil {
		return err
	}
	rec.Outcome, rec.Detail = run.outcome, run.detail
	if run.outcome == "" {
		var result recheckerResult
		if err := json.Unmarshal(run.result, &result); err != nil {
			rec.Outcome, rec.Detail = outcomeFailed, "result does not match the schema: "+err.Error()
		} else {
			rec.Outcome, rec.Detail = result.Verdict, result.Summary
		}
	}
	return nil
}
