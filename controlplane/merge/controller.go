// Package merge reconciles ready WorkItems with GitHub's native merge queue.
package merge

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/queue"
)

const interval = time.Minute

type repository interface {
	MergeSnapshot(context.Context, int) (queue.PullRequest, queue.Settings, error)
	Enqueue(context.Context, string, string) error
	SquashMerge(context.Context, int, string, string, string) error
	Compare(context.Context, string, string) (int, string, error)
	MergeCheckRuns(context.Context, string) ([]github.MergeCheckRun, error)
}

type readiness func(context.Context, controlplane.Key) (int, string, error)

type reconciler struct {
	store     *controlplane.Store
	repo      repository
	decisions *decisions.Decisions
	ready     readiness
}

// NewController runs the Merge step on WorkItem keys.
func NewController(store *controlplane.Store, repo repository, holds *decisions.Decisions, ready func(context.Context, controlplane.Key) (int, string, error)) (*controlplane.Controller, error) {
	r := reconciler{store: store, repo: repo, decisions: holds, ready: ready}
	return controlplane.NewController(store, controlplane.WorkItem, interval, r.reconcile)
}

type entry struct {
	key    controlplane.Key
	row    controlplane.Resource
	record workitem.MergeRecord
}

func activeEntry(phase string) bool {
	return phase == workitem.MergeEnqueueing || phase == workitem.MergeQueued
}

// Deliberate duplication: workitem.reconcile also runs hold maintenance alongside
// its main step. Share the scheduling when another controller needs both.
func (r reconciler) reconcile(ctx context.Context, key controlplane.Key) (time.Duration, error) {
	record, row, err := workitem.LoadMerge(ctx, r.store, key)
	if err != nil {
		return 0, err
	}
	e := entry{key: key, row: row, record: record}
	watchAfter, watchErr := r.watchReleasedHolds(ctx, &e)
	after, err := r.step(ctx, e)
	after = controlplane.Sooner(after, watchAfter)
	return after, errors.Join(watchErr, err)
}

func (r reconciler) step(ctx context.Context, e entry) (time.Duration, error) {
	key, row, record := e.key, e.row, e.record
	if record.Hold != "" {
		return r.stepHold(ctx, e)
	}

	if activeEntry(row.Phase) {
		pr, _, err := r.repo.MergeSnapshot(ctx, record.PR)
		if err != nil {
			return 0, err
		}
		if settled, err := r.observe(ctx, e, pr); settled || err != nil || row.Phase == workitem.MergeQueued {
			return interval, err
		}
	}
	if row.Phase == workitem.MergeSquashing {
		pr, _, err := r.repo.MergeSnapshot(ctx, record.PR)
		if err != nil {
			return 0, err
		}
		if pr.Merged || pr.State == "MERGED" {
			return 0, r.write(ctx, e, workitem.MergeMerged, "", "pull request squash-merged")
		}
	}

	item, err := r.store.Get(ctx, key)
	if err != nil || item.Phase != string(workitem.ReadyToMerge) {
		return 0, err
	}
	number, head, err := r.ready(ctx, key)
	if err != nil || number == 0 || head == "" {
		return 0, err
	}
	if row.Phase == workitem.MergeMerged && number == record.PR {
		return 0, nil
	}
	if number != record.PR || record.ReadySince.IsZero() {
		phase := row.Phase
		if number != record.PR {
			phase = ""
			e.start(number, head, "", "")
		}
		events, err := r.store.Events(ctx, key)
		if err != nil {
			return 0, err
		}
		e.record.ReadySince = time.Now()
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].To == string(workitem.ReadyToMerge) && events[i].From != events[i].To {
				e.record.ReadySince = events[i].RecordedAt
				break
			}
		}
		// Keep the first ready observation even if a later read or the
		// repository's settings prevent a merge on this pass.
		if err := r.write(ctx, e, phase, "", "pull request ready to merge"); err != nil {
			return 0, err
		}
		e.row.Phase = phase
		e.row.Revision++
		row, record = e.row, e.record
	}
	// Read the write's preconditions live, after recomputing readiness. An
	// enqueue already in flight keeps its original removal baseline.
	pr, settings, err := r.repo.MergeSnapshot(ctx, number)
	if err != nil {
		return 0, err
	}
	if activeEntry(row.Phase) && number == record.PR {
		if settled, err := r.observe(ctx, e, pr); settled || err != nil {
			return interval, err
		}
	}
	if pr.Merged || pr.State == "MERGED" {
		e.start(number, head, settings.TargetBranch, pr.LastRemoval.ID)
		return 0, r.write(ctx, e, workitem.MergeMerged, "", "pull request merged")
	}
	if pr.InQueue && pr.Matches(settings.TargetBranch, head) {
		e.start(number, head, settings.TargetBranch, pr.LastRemoval.ID)
		return interval, r.write(ctx, e, workitem.MergeQueued, "", "pull request already queued")
	}

	item, err = r.store.Get(ctx, key)
	if err != nil {
		return 0, err
	}
	text, err := workitem.PullRequestText(item)
	if err != nil {
		return 0, err
	}
	removed := record.HasUnsettledRemoval(number, head)
	action, mismatches := queue.Decide(pr, settings, number, head, text, removed)
	switch action {
	case queue.WrongSettings:
		var details []string
		for _, mismatch := range mismatches {
			details = append(details, fmt.Sprintf("`%s` is %q and must be %q.", mismatch.Name, mismatch.Actual, mismatch.Expected))
		}
		e.record.HoldSequence++
		e.record.Hold = strings.Join(details, " ")
		// Store the new cause before publishing the hold. A retry uses
		// this number until the maintainer releases it.
		return 0, r.write(ctx, e, row.Phase, "", "merge settings hold requested")
	case queue.Enqueue:
		return r.enqueue(ctx, e, number, head, pr, settings.TargetBranch)
	case queue.MergeDirectly:
		return r.mergeDirectly(ctx, e, number, head, settings.TargetBranch, text)
	default:
		return interval, nil
	}
}

func (e *entry) start(number int, head, branch, baseline string) {
	if e.record.PR != number && !e.record.Merged.IsZero() {
		e.record.PastMerges = append(e.record.PastMerges, workitem.MergedHead{
			PR:       e.record.PR,
			Ready:    e.record.ReadySince,
			Merged:   e.record.Merged,
			Enqueues: e.record.Enqueues,
		})
		e.record.Merged = time.Time{}
	}
	if e.record.PR != number || e.record.Head != head {
		e.record.Enqueues = 0
	}
	e.record.PR, e.record.Head, e.record.TargetBranch, e.record.Baseline = number, head, branch, baseline
}

func (r reconciler) write(ctx context.Context, e entry, phase, step, cause string) error {
	if phase == workitem.MergeMerged && e.record.Merged.IsZero() {
		e.record.Merged = time.Now()
	}
	return workitem.WriteMerge(ctx, r.store, e.key, e.row, e.record, phase, step, cause)
}

func (r reconciler) stepHold(ctx context.Context, e entry) (time.Duration, error) {
	issue, err := strconv.Atoi(e.key.ID)
	if err != nil {
		return 0, err
	}
	state, after, err := r.decisions.Hold(ctx, decisions.HoldRequest{
		Number:   issue,
		Category: decisions.HoldMergeSettings,
		Cause:    strconv.Itoa(e.record.HoldSequence),
		What:     e.record.Hold,
	})
	if err != nil {
		return after, err
	}
	if state != decisions.Released {
		return after, nil
	}
	if after > 0 {
		// Keep the released cause's watch durable while normal work resumes.
		e.record.HoldWatches = append(e.record.HoldWatches, e.record.HoldSequence)
	}
	e.record.Hold = ""
	return after, r.write(ctx, e, e.row.Phase, "", "merge settings hold released")
}

func (r reconciler) watchReleasedHolds(ctx context.Context, e *entry) (time.Duration, error) {
	if len(e.record.HoldWatches) == 0 {
		return 0, nil
	}
	issue, err := strconv.Atoi(e.key.ID)
	if err != nil {
		return 0, err
	}
	var after time.Duration
	var pending []int
	for _, seq := range e.record.HoldWatches {
		next, watchErr := r.decisions.WatchReleasedHold(ctx, issue, decisions.HoldMergeSettings, strconv.Itoa(seq))
		if watchErr != nil || next > 0 {
			pending = append(pending, seq)
		}
		err = errors.Join(err, watchErr)
		after = controlplane.Sooner(after, next)
	}
	if len(pending) != len(e.record.HoldWatches) {
		updated := *e
		updated.record.HoldWatches = pending
		if writeErr := r.write(ctx, updated, updated.row.Phase, "", "merge settings comment watches finished"); writeErr != nil {
			return after, errors.Join(err, writeErr)
		}
		e.record.HoldWatches = pending
		e.row.Revision++
	}
	return after, err
}

func (r reconciler) observe(ctx context.Context, e entry, pr queue.PullRequest) (bool, error) {
	outcome, event := queue.Observe(pr, e.record.Baseline)
	switch outcome {
	case queue.Queued:
		return true, r.write(ctx, e, workitem.MergeQueued, "", "pull request queued")
	case queue.Merged:
		return true, r.write(ctx, e, workitem.MergeMerged, "", "pull request merged")
	case queue.Removed:
		removal := workitem.MergeRemoval{PR: e.record.PR, Head: e.record.Head, RemovalEvent: event, Observed: time.Now()}
		if event.Group != "" {
			checks, err := r.repo.MergeCheckRuns(ctx, event.Group)
			if err != nil {
				return false, err
			}
			for _, check := range checks {
				switch check.Conclusion {
				case "failure", "timed_out", "cancelled":
					removal.Checks = append(removal.Checks, workitem.FailedCheck{
						ID:         check.ID,
						Name:       check.Name,
						URL:        check.URL,
						Conclusion: check.Conclusion,
					})
				}
			}
			_, base, err := r.repo.Compare(ctx, e.record.TargetBranch, event.Group)
			if err != nil {
				return false, err
			}
			removal.Base = base
		}
		e.record.Removals = append(e.record.Removals, removal)
		return true, r.write(ctx, e, workitem.MergeRemoved, event.ID, "pull request removed from merge queue")
	default:
		return false, nil
	}
}

func (r reconciler) enqueue(ctx context.Context, e entry, number int, head string, pr queue.PullRequest, branch string) (time.Duration, error) {
	if e.row.Phase != workitem.MergeEnqueueing || e.record.PR != number || e.record.Head != head {
		e.start(number, head, branch, pr.LastRemoval.ID)
		e.record.Enqueues++
		if err := r.write(ctx, e, workitem.MergeEnqueueing, "", "enqueue intent recorded"); err != nil {
			return 0, err
		}
		e.row.Revision++
	}
	// A retry first checks membership, merge and the removal baseline. After
	// a lost response, any of these can establish the outcome of the write.
	if err := r.repo.Enqueue(ctx, pr.ID, head); err != nil {
		latest, _, readErr := r.repo.MergeSnapshot(ctx, number)
		if readErr != nil {
			return 0, errors.Join(err, readErr)
		}
		settled, observeErr := r.observe(ctx, e, latest)
		if settled {
			return interval, observeErr
		}
		return 0, errors.Join(err, observeErr)
	}
	return interval, r.write(ctx, e, workitem.MergeQueued, "", "pull request queued")
}

func (r reconciler) mergeDirectly(ctx context.Context, e entry, number int, head, branch string, text queue.Text) (time.Duration, error) {
	behind, _, err := r.repo.Compare(ctx, branch, head)
	if err != nil || behind != 0 {
		return interval, err
	}
	if e.row.Phase != workitem.MergeSquashing || e.record.PR != number || e.record.Head != head {
		e.start(number, head, branch, "")
		if err := r.write(ctx, e, workitem.MergeSquashing, "", "squash merge intent recorded"); err != nil {
			return 0, err
		}
		e.row.Revision++
	}
	// The reviewed SHA guards the write, and a fresh read observes a merge
	// whose response was lost before a later pass may retry it.
	if err := r.repo.SquashMerge(ctx, number, head, text.Title, text.Body); err != nil {
		pr, _, readErr := r.repo.MergeSnapshot(ctx, number)
		if readErr != nil || (!pr.Merged && pr.State != "MERGED") {
			return 0, errors.Join(err, readErr)
		}
	}
	return 0, r.write(ctx, e, workitem.MergeMerged, "", "pull request squash-merged")
}

// RequeueEntries wakes every recorded entry since a merge group can cover
// multiple PRs and its webhook does not name every member.
func RequeueEntries(ctx context.Context, store *controlplane.Store) error {
	keys, err := store.List(ctx, controlplane.Merge)
	if err != nil {
		return err
	}
	for _, key := range keys {
		row, err := store.Get(ctx, key)
		if err != nil {
			return err
		}
		if activeEntry(row.Phase) {
			store.Requeue(controlplane.Key{Kind: controlplane.WorkItem, ID: key.ID})
		}
	}
	return nil
}
