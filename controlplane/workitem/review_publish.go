package workitem

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/target"
)

func (r reviewController) publishReviews(ctx context.Context, key controlplane.Key, f Facts, cfg target.Config) (time.Duration, error) {
	item, err := r.store.Get(ctx, key)
	if err != nil {
		return 0, err
	}
	rounds, err := itemReviews(ctx, r.store, key)
	if err != nil {
		return 0, err
	}
	// Publish each source review before the carries that link to it.
	slices.SortFunc(rounds, func(a, b Review) int { return cmp.Compare(a.Generation, b.Generation) })
	latest := make(map[string]int64)
	byGeneration := make(map[int64]*Review)
	checkpoints := make(map[string]*github.ReviewRecord)
	for i := range rounds {
		rv := &rounds[i]
		latest[rv.Head] = max(latest[rv.Head], rv.Generation)
		byGeneration[rv.Generation] = rv
		if rv.Reviewer != "" {
			checkpoints[github.ReviewKey(rv.PR, rv.Reviewer)] = &rv.Post
		}
	}

	architecture, err := r.architectureRows(ctx, key)
	if err != nil {
		return 0, err
	}
	for _, stored := range architecture {
		for i := range stored.record.Rounds {
			round := &stored.record.Rounds[i]
			if round.Reviewer != "" {
				checkpoints[github.ReviewKey(stored.record.PR, round.Reviewer)] = &round.Post
			}
		}
	}
	if item.Phase == controlplane.WorkItemDone {
		return r.publishArchitectureReviews(ctx, key, architecture, checkpoints)
	}

	// Include any round just recorded by applyReviews in the same pass.
	f.setReviews(rounds)
	current := f.verdictReview()
	var wait time.Duration
	var publishErr error
	for i := range rounds {
		rv := &rounds[i]
		if rv.Reviewer == "" && rv.CarriedFrom == 0 {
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
			conclude = current.Generation == rv.Generation
		}
		source := byGeneration[rv.CarriedFrom]
		progress, err := r.publishReview(ctx, key, &row, &record, checkpoints, f, source, conclude, cfg)
		if errors.Is(err, controlplane.ErrConflict) {
			r.store.Requeue(key)
			return wait, publishErr
		}
		if err != nil {
			publishErr = errors.Join(publishErr, fmt.Errorf("publish review generation %d: %w", rv.Generation, err))
		}
		wait = controlplane.Sooner(wait, progress.After)
	}
	if source := byGeneration[current.CarriedFrom]; current.Generation == 0 ||
		current.CarriedFrom != 0 && (source == nil || !source.Post.Submitted) {
		progress, err := r.queueReviewCheck(ctx, f)
		wait = controlplane.Sooner(wait, progress.After)
		if errors.Is(err, controlplane.ErrConflict) {
			r.store.Requeue(key)
		} else {
			publishErr = errors.Join(publishErr, err)
		}
	}
	archWait, archErr := r.publishArchitectureReviews(ctx, key, architecture, checkpoints)
	return controlplane.Sooner(wait, archWait), errors.Join(publishErr, archErr)
}

func (r reviewController) publishReview(ctx context.Context, key controlplane.Key, row *gateCheckRow, record *reviewRecord, checkpoints map[string]*github.ReviewRecord, f Facts, source *Review, conclude bool, cfg target.Config) (github.Progress, error) {
	now := r.now()
	rv := &record.Review
	var progress github.Progress
	if rv.CarriedFrom == 0 && (!rv.Post.Submitted || rv.Post.Create.Watching(now)) {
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
		author, waiting, err := r.authorFollowUps(ctx, f.Attempts, rv.Head)
		if err != nil || waiting {
			return progress, err
		}
		// KeepReview recovers a pending or submitted review by its attempt marker.
		progress, err = r.keepRecordedReview(ctx, key, rv.PR, rv.Reviewer, reviewOutput(cfg, *rv, found, checks, authorFollowUpKeys(author)), &rv.Post, checkpoints,
			func(ctx context.Context) error { return row.write(ctx, r.store, row.phase, record) })
		if err != nil || !rv.Post.Submitted {
			return progress, err
		}
	}

	if rv.CarriedFrom == 0 {
		source = rv
	}
	if !conclude || source == nil || !source.Post.Submitted {
		return progress, nil
	}
	check, err := github.ConcludedReviewCheck(issues.ToolPrefix, rv.Head, rv.Risky, rv.Verdict, r.repo.ReviewHTMLURL(source.PR, source.Post.Create.ObjectID))
	if err != nil {
		return progress, err
	}
	checked, err := r.keepReviewCheck(ctx, check, fmt.Sprintf("review/%d", rv.Generation))
	progress.After = controlplane.Sooner(progress.After, checked.After)
	if err == nil && checked.Done && !rv.Concluded {
		rv.Concluded = true
		err = row.write(ctx, r.store, row.phase, record)
	}
	return progress, err
}

func (r reviewController) keepRecordedReview(ctx context.Context, key controlplane.Key, pr int, attempt string, output github.ReviewOutput, post *github.ReviewRecord, checkpoints map[string]*github.ReviewRecord, save func(context.Context) error) (github.Progress, error) {
	now := r.now()
	// KeepReview recovers a pending or submitted review by its attempt marker.
	return r.repo.KeepReview(ctx, now, issues.ToolPrefix, pr, attempt, output, post, github.Scope{
		Save: func(ctx context.Context) error {
			post.Create.DelayRefusal(now, interval)
			if err := save(ctx); err != nil {
				return err
			}
			*checkpoints[github.ReviewKey(pr, attempt)] = *post
			return nil
		},
		Checkpointed: func(_ context.Context, _, marker string) (int64, time.Time, bool, error) {
			if other := checkpoints[marker]; other != nil && other.Create.ObjectID != 0 {
				return other.Create.ObjectID, other.Create.IntentAt, true, nil
			}
			return 0, time.Time{}, false, nil
		},
		Retired: func(ctx context.Context, _, _ string, id int64, delay time.Duration) error {
			return r.store.RecordEvent(ctx, key, fmt.Sprintf("stray review %d retired %s after intent", id, delay))
		},
	})
}

func (r reviewController) queueReviewCheck(ctx context.Context, f Facts) (github.Progress, error) {
	if f.IssueClosed || f.PR == nil || f.PR.Closed || f.PR.Merged {
		return github.Progress{}, nil
	}
	owned, err := r.openedByApp(ctx, f.PR)
	if err != nil || !owned {
		return github.Progress{}, err
	}
	risky := f.risky()
	phase := "queued/ordinary"
	if risky {
		phase = "queued/risky"
	}
	return r.keepReviewCheck(ctx, github.QueuedReviewCheck(issues.ToolPrefix, f.PR.Head, risky), phase)
}

func (r reviewController) keepReviewCheck(ctx context.Context, check github.Check, phase string) (github.Progress, error) {
	publication, err := r.loadGatePublication(ctx, check.Head, check.Name)
	if err != nil {
		return github.Progress{}, err
	}
	now := r.now()
	if publication.phase == phase {
		if !publication.Intent.Watching(now) {
			return github.Progress{Done: true}, nil
		}
		if now.Before(publication.Intent.NextAt) {
			return github.Progress{Done: true, After: publication.Intent.NextAt.Sub(now)}, nil
		}
	}
	// KeepCheck recovers a lost create by head and name. All rounds on a
	// head use this run and checkpoint. Record the phase after the state lands.
	progress, err := r.repo.KeepCheck(ctx, now, &publication.Intent, check, func(ctx context.Context) error {
		return publication.write(ctx, r.store, publication.phase, &publication)
	})
	if err == nil && progress.Done && publication.phase != phase {
		err = publication.write(ctx, r.store, phase, &publication)
	}
	return progress, err
}
