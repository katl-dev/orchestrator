package workitem

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
)

func (r reconciler) stepRemovalCause(ctx context.Context, key controlplane.Key, row controlplane.Resource, record MergeRecord, index, issue int) error {
	removal := &record.Removals[index]
	if removal.Cause == 0 {
		if removal.CauseFiling {
			return nil
		}
		removal.CauseFiling = true
		return r.saveRemoval(ctx, key, row, record, "merge queue cause filing requested", false)
	}
	repeated := slices.ContainsFunc(record.Removals[:index], func(earlier MergeRemoval) bool {
		return earlier.PR == removal.PR && earlier.Head == removal.Head &&
			(earlier.Verdict == "flake" || earlier.Verdict == "environment")
	})
	if !repeated {
		removal.Settled = "retry"
		return r.saveRemoval(ctx, key, row, record, "merge queue removal settled by retry", true)
	}
	if !removal.CauseLinked {
		if issue == removal.Cause {
			removal.Hold = "Intake matched the queue failure's cause to the WorkItem itself."
			return r.saveRemoval(ctx, key, row, record, "merge queue cause hold requested", false)
		}
		item, err := r.issues.RefreshIssue(ctx, issue)
		if err != nil {
			return err
		}
		repository := r.store.Identity().Repository
		// Re-read the link before writing, including after a lost response.
		if !slices.ContainsFunc(item.BlockedBy, func(ref github.IssueRef) bool {
			return ref.Number == removal.Cause && strings.EqualFold(ref.Repository, repository)
		}) {
			if err := r.repo.AddBlockedBy(ctx, issue, removal.Cause); err != nil {
				return err
			}
			r.issues.InvalidateIssue(issue)
		}
		removal.CauseLinked = true
		return r.saveRemoval(ctx, key, row, record, "merge queue cause linked", false)
	}
	cause, err := r.issues.Issue(ctx, removal.Cause)
	if err != nil {
		return err
	}
	if cause.State != "CLOSED" {
		return nil
	}
	removal.Settled = "cause-closed"
	return r.saveRemoval(ctx, key, row, record, "merge queue removal settled by cause closure", true)
}

// A filing hold can take precedence over SettleRemoval. Maintain the batch
// alongside phase computation so intake can finish its hold or comment watch.
func (r reconciler) stepRemovalFilings(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	record, row, err := LoadMerge(ctx, r.store, key)
	if err != nil {
		return 0, err
	}
	var after time.Duration
	for i := range record.Removals {
		removal := &record.Removals[i]
		if !removal.CauseFiling {
			continue
		}
		issue, err := strconv.Atoi(key.ID)
		if err != nil {
			return 0, err
		}
		beforeCause, beforeFiling := removal.Cause, removal.CauseFiling
		next, err := r.fileRemovalCause(ctx, key, row, record, removal, issue)
		if errors.Is(err, controlplane.ErrConflict) {
			return 0, r.removalConflict(key, err)
		}
		if err != nil {
			return 0, err
		}
		if next > 0 && (after == 0 || next < after) {
			after = next
		}
		// Each batch has its own recorded draft key. Reload the revision on
		// the next pass if this batch changed the merge record.
		if removal.Cause != beforeCause || removal.CauseFiling != beforeFiling {
			return after, nil
		}
	}
	return after, nil
}

func (r reconciler) fileRemovalCause(ctx context.Context, key controlplane.Key, row controlplane.Resource, record MergeRecord, removal *MergeRemoval, issue int) (time.Duration, error) {
	if r.filer == nil {
		return 0, errors.New("merge queue cause filing is unavailable")
	}
	title, err := field.NewLine(removal.CauseTitle, field.LineCap)
	if err != nil {
		return 0, err
	}
	body, err := field.NewProse(removal.CauseBody, field.ProseCap)
	if err != nil {
		return 0, err
	}
	// Filing uses the same draft key after a restart. Hash the opaque event
	// ID to fit intake's slug and length constraints.
	digest := sha256.Sum256([]byte(removal.ID))
	result, after, err := r.filer.File(ctx, filing.Batch{
		Source: removal.PR, Home: issue,
		Drafts: []filing.Draft{{Key: fmt.Sprintf("merge-cause-%x", digest[:24]), Title: title, Body: body, Kind: "task", Defect: true}},
	})
	if err != nil {
		return 0, err
	}
	switch result.State {
	case filing.Filed:
		if len(result.Issues) != 1 || result.Issues[0] <= 0 {
			return 0, errors.New("merge queue cause filing has no standing issue")
		}
		removal.Cause, removal.CauseFiling = result.Issues[0], after > 0
	case filing.Refused:
		removal.CauseFiling = false
		removal.Hold = "Intake refused to file the merge queue failure's cause."
	default:
		return after, nil
	}
	return after, r.writeRemovalChange(ctx, key, row, record, "merge queue cause filing updated", false)
}
