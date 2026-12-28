package workitem

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

func (r reviewController) publishReviews(ctx context.Context, key controlplane.Key, f Facts) (time.Duration, error) {
	item, err := r.store.Get(ctx, key)
	if err != nil || item.Phase == controlplane.WorkItemDone {
		return 0, err
	}
	rounds, err := itemReviews(ctx, r.store, key)
	if err != nil {
		return 0, err
	}
	latest := make(map[string]int64)
	checkpoints := make(map[string]*Review)
	for i := range rounds {
		rv := &rounds[i]
		latest[rv.Head] = max(latest[rv.Head], rv.Generation)
		if rv.Reviewer != "" {
			checkpoints[github.ReviewKey(rv.PR, rv.Reviewer)] = rv
		}
	}

	// Include any round just recorded by applyReviews in the same pass.
	f.Reviews = rounds
	current := f.verdictReview().Generation
	var wait time.Duration
	var publishErr error
	for i := range rounds {
		rv := &rounds[i]
		if rv.Reviewer == "" {
			continue
		}
		var record reviewRecord
		var row gateCheckRow
		if err := row.load(ctx, r.store, reviewKey(key, rv.Generation), &record); err != nil {
			return wait, errors.Join(publishErr, err)
		}
		*rv = record.Review
		conclude := latest[rv.Head] == rv.Generation
		if f.PR != nil && f.PR.Head == rv.Head {
			conclude = current == rv.Generation
		}
		progress, err := r.publishReview(ctx, key, &row, &record, checkpoints, f, conclude)
		if errors.Is(err, controlplane.ErrConflict) {
			r.store.Requeue(key)
			break
		}
		if err != nil {
			publishErr = errors.Join(publishErr, fmt.Errorf("publish review from attempt %s: %w", rv.Reviewer, err))
		}
		wait = controlplane.Sooner(wait, progress.After)
	}
	return wait, publishErr
}

func (r reviewController) publishReview(ctx context.Context, key controlplane.Key, row *gateCheckRow, record *reviewRecord, checkpoints map[string]*Review, f Facts, conclude bool) (github.Progress, error) {
	now := r.now()
	rv := &record.Review
	var progress github.Progress
	if !rv.Post.Submitted || rv.Post.Create.Watching(now) {
		if rv.Post.Create.Refused && !rv.Post.Submitted {
			if f.PR != nil && f.PR.Number == rv.PR {
				if f.PR.Head != rv.Head {
					return progress, nil
				}
			} else {
				pr, err := r.issues.PR(ctx, rv.PR)
				if errors.Is(err, github.ErrNotFound) || err == nil && pr.HeadOID != rv.Head {
					return progress, nil
				}
				if err != nil {
					return progress, err
				}
			}
		}
		found, checks, err := recordedReviewResults(*rv, f.Attempts)
		if err != nil {
			return progress, err
		}
		// KeepReview recovers a pending or submitted review by its attempt marker.
		progress, err = r.repo.KeepReview(ctx, now, issues.ToolPrefix, rv.PR, rv.Reviewer, reviewOutput(*rv, found, checks), &rv.Post, github.Scope{
			Save: func(ctx context.Context) error {
				delayRefusedCreate(&rv.Post.Create, now)
				if err := row.write(ctx, r.store, row.phase, record); err != nil {
					return err
				}
				*checkpoints[github.ReviewKey(rv.PR, rv.Reviewer)] = *rv
				return nil
			},
			Checkpointed: func(_ context.Context, _, marker string) (int64, time.Time, bool, error) {
				if other := checkpoints[marker]; other != nil && other.Post.Create.ObjectID != 0 {
					return other.Post.Create.ObjectID, other.Post.Create.IntentAt, true, nil
				}
				return 0, time.Time{}, false, nil
			},
			Retired: func(ctx context.Context, _, _ string, id int64, delay time.Duration) error {
				return r.store.RecordEvent(ctx, key, fmt.Sprintf("stray review %d retired %s after intent", id, delay))
			},
		})
		if err != nil || !rv.Post.Submitted {
			return progress, err
		}
	}

	if !conclude {
		return progress, nil
	}
	publication, err := r.loadGatePublication(ctx, rv.Head, issues.ReviewCheckName(issues.ToolPrefix))
	if err != nil {
		return progress, err
	}
	if rv.Concluded {
		if !publication.Intent.Watching(now) {
			return progress, nil
		}
		if now.Before(publication.Intent.NextAt) {
			progress.After = controlplane.Sooner(progress.After, publication.Intent.NextAt.Sub(now))
			return progress, nil
		}
	}
	check, err := github.ConcludedReviewCheck(issues.ToolPrefix, rv.Head, rv.Risky, rv.Verdict, r.repo.ReviewHTMLURL(rv.PR, rv.Post.Create.ObjectID))
	if err != nil {
		return progress, err
	}
	// KeepCheck recovers a lost create by head and name. All rounds on a
	// head use this same run and checkpoint.
	checked, err := r.repo.KeepCheck(ctx, now, &publication.Intent, check, func(ctx context.Context) error {
		return publication.write(ctx, r.store, "", &publication)
	})
	progress.After = controlplane.Sooner(progress.After, checked.After)
	if err == nil && checked.Done && !rv.Concluded {
		rv.Concluded = true
		err = row.write(ctx, r.store, row.phase, record)
	}
	return progress, err
}
