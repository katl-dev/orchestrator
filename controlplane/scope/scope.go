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
	now      func() time.Time
}

// NewController creates the repository-wide WorkItem admission controller.
func NewController(store *controlplane.Store, cache *github.Cache, admitter *admission.Admitter, client *github.Client) (*controlplane.Controller, error) {
	controller, err := newController(store, cache, admitter, client, time.Now)
	if err == nil {
		store.AwaitDependencyGraph()
		// The cache has one resync callback, and the spread pass also follows
		// the state of its standing issues.
		cache.OnResync(store.AwaitDependencyGraph, func() { store.Requeue(controlplane.ScopeKey, controlplane.SpreadKey) })
	}
	return controller, err
}

func newController(store *controlplane.Store, source issueSource, admitter issueAdmitter, client controlGitHub, now func() time.Time) (*controlplane.Controller, error) {
	r := reconciler{store: store, source: source, admitter: admitter, github: client, now: now}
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
	if record.Issue.ObjectID == 0 || priorityErr != nil {
		return after, cleanupErr
	}
	allowed, err := control.AllowsWork(ctx, r.store, r.source, r.github.ReopenIssue, r.admitter.TrustedAccount)
	if err != nil || !allowed {
		return after, errors.Join(cleanupErr, err)
	}
	return after, errors.Join(cleanupErr, r.admit(ctx, cfg, view, record, holds, generation))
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

func (r reconciler) admit(ctx context.Context, cfg target.Config, view scopeView, record control.Record, holds []decisions.HoldView, generation uint64) error {
	order := view.Order
	for i, issue := range view.Issues {
		_, inScope := slices.BinarySearch(view.admissible, issue.Number)
		// Apply the supported issue selection to milestone blockers too. Any
		// blocker outside this repository leaves the issue waiting.
		if !inScope || !issue.Selected || view.Foreign[issue.Number] || r.store.DependencyWaiting(issue.Number) {
			continue
		}
		if slices.ContainsFunc(holds, func(hold decisions.HoldView) bool {
			return hold.Number == issue.Number && hold.Category == decisions.HoldDependencyCycle && hold.Active()
		}) {
			continue
		}
		item, err := r.store.Get(ctx, controlplane.IssueKey(issue.Number))
		if err != nil {
			return err
		}
		if item.Revision != 0 {
			continue
		}
		ready, err := r.blockersMerged(ctx, issue.Blockers, record)
		if err != nil {
			return err
		}
		order.Open[i].Ready = ready
	}

	for _, ranked := range controlplane.WorkOrder(order) {
		if r.store.DependencyWaiting(ranked.Number) {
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
