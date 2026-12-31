package workitem

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/field"
)

func (removal MergeRemoval) holdPending() bool {
	return removal.Hold != "" && removal.Settled == ""
}

func (removal MergeRemoval) needsJudgeOrRebase() bool {
	switch removal.Reason {
	case "failed_checks", "checks_timed_out":
		return true
	default:
		return false
	}
}

func (r reconciler) decideRemoval(ctx context.Context, key controlplane.Key, issue int, f Facts, judgeDue bool) error {
	pr, attempts := f.PR, f.Attempts
	record, row, err := LoadMerge(ctx, r.store, key)
	if err != nil {
		return err
	}
	for i := range record.Removals {
		removal := &record.Removals[i]
		if removal.PR != pr.Number || removal.Head != pr.Head || removal.Settled != "" || removal.Hold != "" {
			continue
		}
		if removal.Reason == "merge_conflict" || removal.needsJudgeOrRebase() {
			if judgeDue {
				return r.dispatchJourneyJudge(ctx, key, f, SettleRemoval)
			}
			if slices.ContainsFunc(attempts, func(attempt controlplane.AttemptRecord) bool {
				return judgesJourney(attempt) && busy(attempt)
			}) {
				return nil
			}
			switch {
			case removal.Reason != "merge_conflict":
				return r.stepJudgedRemoval(ctx, key, row, record, i, issue, pr, attempts)
			case f.JourneyFix && findRemovalAttempt(attempts, removal.RebaseGeneration, controlplane.KindRebase, "", removal.Head) == nil:
				removal.Settled = "rebase-handover"
			default:
				return r.stepRebaseRemoval(ctx, key, row, record, i, issue, pr, attempts)
			}
		} else if removal.Reason == "manual" {
			if err := r.decideManualRemoval(ctx, removal); err != nil {
				return err
			}
		} else if slices.ContainsFunc(record.Removals[:i], func(earlier MergeRemoval) bool {
			return earlier.PR == pr.Number && earlier.Head == pr.Head && earlier.Reason != "manual" && earlier.Reason != "merge_conflict" && !earlier.needsJudgeOrRebase()
		}) {
			removal.Hold = "GitHub removed the pull request again and gave no reason."
			if removal.Reason != "" {
				removal.Hold = fmt.Sprintf("GitHub removed the pull request again with reason %s.", field.CodeSpan(removal.Reason))
			}
		} else {
			removal.Settled = "retry"
		}

		// Record the statement before publishing it. The next pass uses this
		// event's identity even if the head changes or the controller restarts.
		settled := removal.Settled != ""
		cause := "merge queue removal hold requested"
		if settled {
			cause = "merge queue removal settled by " + removal.Settled
		}
		err := r.writeRemovalChange(ctx, key, row, record, cause, settled)
		if errors.Is(err, controlplane.ErrConflict) {
			r.store.Requeue(key)
			return nil
		}
		return err
	}
	return nil
}

func (r reconciler) prWorkAdmitted(ctx context.Context, key controlplane.Key, issue int, pr *PRFact, head string) (bool, error) {
	owned, err := r.openedByApp(ctx, pr)
	if err != nil || !owned {
		return false, err
	}
	admitted, err := r.material.HeadAdmitted(ctx, key, Branch(issue), head)
	if err != nil || !admitted {
		return false, err
	}
	cfg, _, _ := r.store.Target()
	material, err := r.material.IssueMaterial(ctx, issue, cfg.Work.ReadyLabel)
	return material.Admitted, err
}

func (r reconciler) decideManualRemoval(ctx context.Context, removal *MergeRemoval) error {
	if removal.ActorID != 0 {
		appID, err := r.repo.AppAccountID(ctx)
		if err != nil {
			return err
		}
		if removal.ActorID == appID {
			removal.Settled = "app"
			return nil
		}
	}
	switch {
	case removal.ActorLogin != "":
		removal.Hold = fmt.Sprintf("%s manually removed the pull request.", field.CodeSpan(removal.ActorLogin))
	case removal.ActorID != 0:
		removal.Hold = fmt.Sprintf("GitHub account ID %d manually removed the pull request.", removal.ActorID)
	default:
		removal.Hold = "The pull request was removed manually and the actor is unknown."
	}
	return nil
}

func (r reconciler) stepRemovalHolds(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	record, row, err := LoadMerge(ctx, r.store, key)
	if err != nil || len(record.Removals) == 0 {
		return 0, err
	}
	issue, err := strconv.Atoi(key.ID)
	if err != nil {
		return 0, err
	}
	var after time.Duration
	for i := range record.Removals {
		removal := &record.Removals[i]
		if !removal.holdPending() && !removal.WatchHold {
			continue
		}
		cause := url.PathEscape(removal.ID)
		var next time.Duration
		var holdErr error
		var why string
		var settled bool
		if removal.holdPending() {
			var state decisions.HoldState
			state, next, holdErr = r.decisions.Hold(ctx, decisions.HoldRequest{
				Number:   issue,
				Category: decisions.HoldQueueRemoval,
				Cause:    cause,
				What:     removal.Hold,
			})
			if holdErr == nil && state == decisions.Released {
				removal.Settled = "maintainer-release"
				removal.WatchHold = next > 0
				why = "merge queue removal settled by maintainer release"
				settled = true
			}
		} else {
			next, holdErr = r.decisions.WatchReleasedHold(ctx, issue, decisions.HoldQueueRemoval, cause)
			if holdErr == nil && next == 0 {
				removal.WatchHold = false
				why = "merge queue removal comment watch finished"
			}
		}
		after = controlplane.Sooner(after, next)
		err = errors.Join(err, holdErr)
		if why == "" {
			continue
		}
		writeErr := r.writeRemovalChange(ctx, key, row, record, why, settled)
		if errors.Is(writeErr, controlplane.ErrConflict) {
			r.store.Requeue(key)
			return after, err
		}
		if writeErr != nil {
			return after, errors.Join(err, writeErr)
		}
		row.Revision++
	}
	return after, err
}

func (r reconciler) writeRemovalChange(ctx context.Context, key controlplane.Key, row controlplane.Resource, record MergeRecord, cause string, settled bool) error {
	// A fresh pass skips settled events in the record, and the revision fences
	// a stale pass. Record the settlement event in the same write, without a
	// step that could collide with an opaque GitHub event ID.
	return writeMerge(ctx, r.store, key, record, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            row.Phase,
		Cause:            cause,
		RecordEvent:      settled,
	})
}
