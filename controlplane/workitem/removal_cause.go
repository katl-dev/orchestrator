package workitem

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/issues"
)

func (record MergeRecord) repeatedFailure(index int) bool {
	removal := record.Removals[index]
	return slices.ContainsFunc(record.Removals[:index], func(earlier MergeRemoval) bool {
		return earlier.PR == removal.PR && earlier.Head == removal.Head &&
			(earlier.Verdict == "flake" || earlier.Verdict == "environment")
	})
}

func (removal MergeRemoval) causePending() bool {
	return removal.Cause == 0 && removal.Hold == "" && (removal.Verdict == "flake" || removal.Verdict == "environment")
}

func (r reconciler) stepRemovalCause(ctx context.Context, key controlplane.Key, row controlplane.Resource, record MergeRecord, index, issue int) error {
	removal := &record.Removals[index]
	if removal.Cause == 0 {
		return nil
	}
	if !record.repeatedFailure(index) {
		removal.Settled = "retry"
		return r.saveRemoval(ctx, key, row, record, "merge queue removal settled by retry", true)
	}
	if !removal.CauseLinked {
		hold, err := r.linkRemovalCause(ctx, issue, removal.Cause)
		if err != nil {
			return err
		}
		if hold != "" {
			removal.Hold = hold
			return r.saveRemoval(ctx, key, row, record, "merge queue cause hold requested", false)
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

var errExternalCauseBlocker = errors.New("dependency outside the target repository")

func (r reconciler) linkRemovalCause(ctx context.Context, issue, cause int) (string, error) {
	return r.linkBlocker(ctx, issue, cause, "queue failure cause")
}

func (r reconciler) linkBlocker(ctx context.Context, issue, cause int, description string) (string, error) {
	repository := r.store.Identity().Repository
	readLink := func() (bool, error) {
		item, err := r.issues.RefreshIssue(ctx, issue)
		return slices.ContainsFunc(item.BlockedBy, func(ref github.IssueRef) bool {
			return ref.Number == cause && strings.EqualFold(ref.Repository, repository)
		}), err
	}
	// The live read finds a link whose write or checkpoint was lost.
	if linked, err := readLink(); err != nil || linked {
		return "", err
	}
	cycle, err := issues.ClosesCycle(issue, cause, func(number int) ([]int, error) {
		item, err := r.issues.RefreshIssue(ctx, number)
		if errors.Is(err, github.ErrNotFound) || err == nil && item.State == "CLOSED" {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var blockers []int
		for _, ref := range item.BlockedBy {
			if !strings.EqualFold(ref.Repository, repository) {
				return nil, errExternalCauseBlocker
			}
			blockers = append(blockers, ref.Number)
		}
		return blockers, nil
	})
	switch {
	case cycle:
		return fmt.Sprintf("Linking %s #%d would create a dependency cycle.", description, cause), nil
	case errors.Is(err, errExternalCauseBlocker):
		return fmt.Sprintf("Cannot check the dependency of %s #%d outside this repository.", description, cause), nil
	case err != nil:
		return "", err
	}
	writeErr := r.repo.AddBlockedBy(ctx, issue, cause)
	var status *github.StatusError
	refused := errors.As(writeErr, &status) && status.Status == http.StatusUnprocessableEntity
	if writeErr != nil && !refused {
		return "", writeErr
	}
	linked, err := readLink()
	if err != nil {
		return "", err
	}
	if linked {
		r.issues.InvalidateIssue(issue)
		return "", nil
	}
	if refused {
		return fmt.Sprintf("GitHub refused the dependency on %s #%d.", description, cause), nil
	}
	return "", fmt.Errorf("GitHub has not confirmed that #%d blocks #%d", cause, issue)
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
		if !removal.CauseFiling && !removal.causePending() {
			continue
		}
		issue, err := strconv.Atoi(key.ID)
		if err != nil {
			return 0, err
		}
		beforeCause, beforeFiling, beforeHold := removal.Cause, removal.CauseFiling, removal.Hold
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
		if removal.Cause != beforeCause || removal.CauseFiling != beforeFiling || removal.Hold != beforeHold {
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
