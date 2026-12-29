// Package scope reconciles the target repository's ready issues into WorkItems.
package scope

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/target"
)

const (
	interval  = time.Minute
	skipLabel = prefix + "/skip"
)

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
		cache.OnResync(store.AwaitDependencyGraph, func() { store.Requeue(controlplane.ScopeKey) })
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
		view.selected = nil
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

type scopeIssueKind struct {
	index int
	kind  string
}

type scopeView struct {
	issues     []issues.ScopeIssue
	order      controlplane.OrderInput
	foreign    map[int]bool
	selected   map[int]bool
	admissible []int
}

func (r reconciler) collect(ctx context.Context, cfg target.Config, open []github.Issue, record control.Record, app int64) (scopeView, error) {
	repository := r.store.Identity().Repository
	scopeIssues := make([]issues.ScopeIssue, 0, len(open))
	issueKinds := make(map[int]scopeIssueKind, len(open))
	order := controlplane.OrderInput{
		Open:        make([]controlplane.OrderIssue, 0, len(open)),
		BlockedBy:   make(map[int][]int),
		TopPriority: cfg.Priority.TopRank(),
	}
	foreignBlockers := make(map[int]bool)
	var milestone int
	skipRelease, err := release.IssueSkipper(ctx, r.store, app)
	if err != nil {
		return scopeView{}, err
	}
	for _, snapshot := range open {
		// The list can still include a snapshot that a webhook invalidated.
		// Refresh every vertex before its labels and links affect the graph.
		issue, err := r.source.Issue(ctx, snapshot.Number)
		if errors.Is(err, github.ErrNotFound) {
			continue
		}
		if err != nil {
			return scopeView{}, fmt.Errorf("read open issue #%d: %w", snapshot.Number, err)
		}
		if issue.State != "OPEN" {
			continue
		}
		if cfg.Scope.Milestone != "" && issue.Milestone.Title == cfg.Scope.Milestone {
			milestone = issue.Milestone.Number
		}
		labels := slices.Collect(maps.Keys(issue.Labels))
		facts := cfg.Labels.Read(labels, issue.Type)
		entry, blockers, foreign := orderEntry(cfg, repository, issue, facts)
		foreignBlockers[issue.Number] = foreign
		issueKinds[issue.Number] = scopeIssueKind{index: len(scopeIssues), kind: facts.Kind}
		skipped := skipsIssue(record, issue, app) || skipRelease(issue) || facts.Excluded || slices.ContainsFunc(labels, func(label string) bool { return strings.EqualFold(label, skipLabel) })
		admitted := false
		if !skipped {
			admitted, err = r.admitter.IssueAdmitted(ctx, issue, cfg.Work.ReadyLabel)
			if err != nil {
				return scopeView{}, fmt.Errorf("check cached admission of issue #%d: %w", issue.Number, err)
			}
		}
		entry.Selected = entry.Selected && admitted && !skipped
		scopeIssues = append(scopeIssues, issues.ScopeIssue{
			Number: issue.Number, Milestone: issue.Milestone.Number, Selected: entry.Selected,
			Admitted: admitted, Skipped: skipped,
			TopPriority: entry.Priority > 0 && entry.Priority == order.TopPriority, Blockers: blockers,
		})
		order.Open = append(order.Open, entry)
		if len(blockers) != 0 {
			order.BlockedBy[issue.Number] = blockers
		}
	}

	selected := selectBlockingSpikes(scopeIssues, order.Open, issueKinds)
	named := cfg.Scope.Milestone != ""
	scoped := issues.Scope(scopeIssues, named, milestone)
	if named {
		maps.DeleteFunc(selected, func(n int, _ bool) bool {
			_, inScope := slices.BinarySearch(scoped.Admissible, n)
			return !inScope
		})
	}
	return scopeView{issues: scopeIssues, order: order, foreign: foreignBlockers, selected: selected, admissible: scoped.Admissible}, nil
}

func (r reconciler) admit(ctx context.Context, cfg target.Config, view scopeView, record control.Record, holds []decisions.HoldView, generation uint64) error {
	order := view.order
	for i, issue := range view.issues {
		_, inScope := slices.BinarySearch(view.admissible, issue.Number)
		// Apply the supported issue selection to milestone blockers too. Any
		// blocker outside this repository leaves the issue waiting.
		if !inScope || !issue.Selected || view.foreign[issue.Number] || r.store.DependencyWaiting(issue.Number) {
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

// selectBlockingSpikes extends selection through eligible open design and spike blockers.
// It returns graph selection, including design blockers that do not gain admission.
func selectBlockingSpikes(scopeIssues []issues.ScopeIssue, orderIssues []controlplane.OrderIssue, issueKinds map[int]scopeIssueKind) map[int]bool {
	var walk []int
	seen := make(map[int]bool)
	for i, issue := range scopeIssues {
		if issue.Selected && issue.Admitted && !issue.Skipped {
			seen[issue.Number] = true
			walk = append(walk, i)
		}
	}
	for len(walk) > 0 {
		i := walk[len(walk)-1]
		walk = walk[:len(walk)-1]
		for _, n := range scopeIssues[i].Blockers {
			blocker, open := issueKinds[n]
			if !open || seen[n] || (blocker.kind != "spike" && blocker.kind != "design") {
				continue
			}
			issue := &scopeIssues[blocker.index]
			if !issue.Admitted || issue.Skipped {
				continue
			}
			seen[n] = true
			if blocker.kind == "spike" {
				issue.Selected = true
				orderIssues[blocker.index].Selected = true
			}
			walk = append(walk, blocker.index)
		}
	}
	return seen
}

// OrderEntry derives the work order's issue facts and local dependency edges.
// Foreign blockers prevent admission but cannot raise a local issue's rank.
func OrderEntry(cfg target.Config, repository string, issue github.Issue) (entry controlplane.OrderIssue, blockers []int, foreign bool) {
	labels := slices.Collect(maps.Keys(issue.Labels))
	return orderEntry(cfg, repository, issue, cfg.Labels.Read(labels, issue.Type))
}

func orderEntry(cfg target.Config, repository string, issue github.Issue, facts issues.LabelFacts) (entry controlplane.OrderIssue, blockers []int, foreign bool) {
	priority := cfg.Priority.Rank(issue.FieldValues[cfg.Priority.Field])
	selected := !facts.Excluded && (facts.Kind == "task" || (facts.Kind == "design" && priority > 0))
	for _, ref := range issue.BlockedBy {
		if strings.EqualFold(ref.Repository, repository) {
			blockers = append(blockers, ref.Number)
		} else {
			foreign = true
		}
	}
	return controlplane.OrderIssue{Number: issue.Number, Priority: priority, Selected: selected}, blockers, foreign
}

func (r reconciler) blockersMerged(ctx context.Context, numbers []int, record control.Record) (bool, error) {
	for _, n := range numbers {
		if skipsNumber(record, n) {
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
