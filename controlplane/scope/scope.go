// Package scope reconciles the target repository's ready issues into WorkItems.
package scope

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/controlplane/selection"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/target"
)

const interval = time.Minute

type issueSource interface {
	OpenIssues() []github.Issue
	OpenPRs() []github.PR
	HasResynced() bool
	IssueFields() ([]issues.SingleSelectField, bool)
	Issue(context.Context, int) (github.Issue, error)
	RefreshIssue(context.Context, int) (github.Issue, error)
	InvalidateIssue(int)
}

type issueAdmitter interface {
	IssueAdmitted(context.Context, github.Issue, string) (bool, error)
	IssueMaterial(context.Context, int, string) (admission.Material, error)
	TrustedAccount(context.Context, int64) (bool, error)
}

type reconciler struct {
	store    *controlplane.Store
	source   issueSource
	admitter issueAdmitter
	github   controlGitHub
	branch   func(int) string
	now      func() time.Time
}

// NewController creates the repository-wide WorkItem admission controller.
func NewController(store *controlplane.Store, cache *github.Cache, admitter *admission.Admitter, client *github.Client, branch func(int) string) (*controlplane.Controller, error) {
	controller, err := newController(store, cache, admitter, client, branch, time.Now)
	if err == nil {
		store.AwaitDependencyGraph()
		cache.OnResync(store.AwaitDependencyGraph, func() { store.Requeue(controlplane.ScopeKey) })
	}
	return controller, err
}

func newController(store *controlplane.Store, source issueSource, admitter issueAdmitter, client controlGitHub, branch func(int) string, now func() time.Time) (*controlplane.Controller, error) {
	r := reconciler{store: store, source: source, admitter: admitter, github: client, branch: branch, now: now}
	return controlplane.NewController(store, controlplane.Scope, interval, r.reconcile)
}

func (r reconciler) reconcile(ctx context.Context, _ controlplane.Key) (time.Duration, error) {
	generation := r.store.DependencyGraphGeneration()
	cfg, _, ok := r.store.Target()
	if !ok {
		return interval, nil
	}
	record, err := control.Read(ctx, r.store)
	if err != nil {
		return 0, err
	}
	now := r.now()
	progress, seen, watchErr := r.stepControl(ctx, &record, now)
	after := interval
	if progress.After > 0 {
		after = min(after, progress.After)
	}
	_, priorityErr := cfg.Priority.CheckFields(r.source.IssueFields())
	synced := r.source.HasResynced()
	open := r.source.OpenIssues()
	app, strayErr := r.github.AppAccountID(ctx)
	if strayErr == nil && record.Issue.ObjectID != 0 {
		var strayAfter time.Duration
		strayAfter, strayErr = r.retireStrays(ctx, &record, now, seen, open, app)
		after = min(after, strayAfter)
	}
	cleanupErr := errors.Join(watchErr, strayErr, priorityErr)
	holds, err := decisions.ListHolds(ctx, r.store)
	if err != nil {
		return after, errors.Join(cleanupErr, err)
	}
	// Recover issue-level write checkpoints even when collection or priority
	// validation is temporarily unavailable.
	for _, hold := range holds {
		if hold.Category == decisions.HoldDependencyCycle {
			r.store.Requeue(controlplane.IssueKey(hold.Number))
		}
	}
	if !synced {
		return after, cleanupErr
	}
	view, err := r.collect(ctx, cfg, open, record, app)
	if err != nil {
		return after, errors.Join(cleanupErr, err)
	}
	if priorityErr != nil {
		// Membership does not depend on rank, but selection cannot rely on
		// priorities until the configured field has been read in full.
		view.Selected = nil
	}
	if !r.publishDependencies(generation, view, holds) {
		return after, cleanupErr
	}
	if priorityErr != nil {
		return after, cleanupErr
	}
	input, err := r.orderInput(ctx, view, record, holds)
	if err != nil {
		return after, errors.Join(cleanupErr, err)
	}
	order := controlplane.WorkOrder(input)
	if !r.store.PublishWorkOrder(generation, order) {
		return after, cleanupErr
	}
	allowed, err := control.AllowsWork(ctx, r.store, r.source, r.github.ReopenIssue, r.admitter.TrustedAccount)
	if err != nil || !allowed {
		return after, errors.Join(cleanupErr, err)
	}
	return after, errors.Join(cleanupErr, r.admit(ctx, cfg, order, generation))
}

type scopeView struct {
	selection.View
	admissible []int
}

func (r reconciler) collect(ctx context.Context, cfg target.Config, open []github.Issue, record control.Record, app int64) (scopeView, error) {
	skipRelease, err := release.IssueSkipper(ctx, r.store, app)
	if err != nil {
		return scopeView{}, err
	}
	view, err := selection.Collect(ctx, cfg, r.store.Identity().Repository, open, r.source, r.admitter, record, app, skipRelease)
	if err != nil {
		return scopeView{}, err
	}
	named := cfg.Scope.Milestone != ""
	scoped := issues.Scope(view.Issues, named, view.Milestone)
	if named {
		maps.DeleteFunc(view.Selected, func(n int, _ bool) bool {
			_, inScope := slices.BinarySearch(scoped.Admissible, n)
			return !inScope
		})
	}
	return scopeView{View: view, admissible: scoped.Admissible}, nil
}

func (r reconciler) orderInput(ctx context.Context, view scopeView, record control.Record, holds []decisions.HoldView) (controlplane.OrderInput, error) {
	inWork, _, err := release.InWork(ctx, r.store)
	if err != nil {
		return controlplane.OrderInput{}, err
	}
	if _, err := view.ApplyDeliveryHistory(ctx, r.store, r.source.OpenPRs(), r.branch); err != nil {
		return controlplane.OrderInput{}, err
	}
	held := decisions.ActiveHoldIssues(holds)
	order := view.Order
	if inWork != nil {
		order.Milestone = make(map[int]bool)
		order.Plan = inWork.Plan
	}
	for i, issue := range view.Issues {
		n := issue.Number
		if inWork != nil && inWork.Milestone != 0 && issue.Milestone == inWork.Milestone {
			order.Milestone[n] = true
		}
		entry := &order.Open[i]
		if issue.Skipped || issue.Held || held[n] || r.store.DependencyWaiting(n) {
			continue
		}
		item, err := r.store.Get(ctx, controlplane.IssueKey(n))
		if err != nil {
			return controlplane.OrderInput{}, err
		}
		if item.Revision != 0 {
			// An admitted WorkItem continues even if selection or foreign
			// dependencies change. A hold can also live on its PR or merge.
			entry.Ready = item.Phase != controlplane.WorkItemDone && item.Phase != controlplane.WorkItemWaitMaintainer
			continue
		}
		_, inScope := slices.BinarySearch(view.admissible, n)
		if !inScope || !issue.Selected || view.Foreign[n] {
			continue
		}
		ready, err := r.blockersMerged(ctx, issue.Blockers, record)
		if err != nil {
			return controlplane.OrderInput{}, err
		}
		entry.Ready = ready
	}
	return order, nil
}

func (r reconciler) admit(ctx context.Context, cfg target.Config, order []controlplane.Ranked, generation uint64) error {
	for _, ranked := range order {
		if r.store.DependencyWaiting(ranked.Number) {
			continue
		}
		item, err := r.store.Get(ctx, controlplane.IssueKey(ranked.Number))
		if err != nil {
			return err
		}
		if item.Revision != 0 {
			continue
		}
		material, err := r.admitter.IssueMaterial(ctx, ranked.Number, cfg.Work.ReadyLabel)
		if err != nil {
			return fmt.Errorf("refresh admission of issue #%d: %w", ranked.Number, err)
		}
		if !material.Admitted {
			continue
		}
		// An existing admit checkpoint makes this a no-op. Revision zero fences
		// creation when a WorkItem exists without that checkpoint. If a resync
		// invalidates the graph at commit, its notification queues another pass.
		_, err = r.store.AdmitIssue(ctx, ranked.Number, generation, controlplane.Change{
			ExpectedRevision: 0,
			Phase:            "admitted",
			Data:             fmt.Appendf(nil, `{"issue":%d}`, ranked.Number),
			Cause:            fmt.Sprintf("admitted at place %d", ranked.Place),
			Step:             "admit",
		})
		if err != nil && !errors.Is(err, controlplane.ErrConflict) {
			return fmt.Errorf("admit issue #%d: %w", ranked.Number, err)
		}
	}
	return nil
}

func (r reconciler) blockersMerged(ctx context.Context, numbers []int, record control.Record) (bool, error) {
	for _, n := range numbers {
		if control.SkipsNumber(record, n) {
			return false, nil
		}
		issue, err := r.source.Issue(ctx, n)
		if errors.Is(err, github.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read blocker #%d: %w", n, err)
		}
		// A completed close also covers a design issue after its drafts are filed.
		if issue.State != "CLOSED" || issue.StateReason != "COMPLETED" {
			return false, nil
		}
	}
	return true, nil
}
