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
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/target"
)

const (
	interval  = time.Minute
	skipLabel = prefix + "/skip"
)

type issueSource interface {
	OpenIssues() []github.Issue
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
	return newController(store, cache, admitter, client, time.Now)
}

func newController(store *controlplane.Store, source issueSource, admitter issueAdmitter, client controlGitHub, now func() time.Time) (*controlplane.Controller, error) {
	r := reconciler{store: store, source: source, admitter: admitter, github: client, now: now}
	return controlplane.NewController(store, controlplane.Scope, interval, r.reconcile)
}

func (r reconciler) reconcile(ctx context.Context, _ controlplane.Key) (time.Duration, error) {
	cfg, _, ok := r.store.Target()
	if !ok {
		return interval, nil
	}
	record, err := readControl(ctx, r.store)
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
	if record.Issue.ObjectID == 0 {
		return after, errors.Join(watchErr, priorityErr)
	}

	open := r.source.OpenIssues()
	app, strayErr := r.github.AppAccountID(ctx)
	if strayErr == nil {
		var strayAfter time.Duration
		strayAfter, strayErr = r.retireStrays(ctx, &record, now, seen, open, app)
		after = min(after, strayAfter)
	}
	cleanupErr := errors.Join(watchErr, strayErr, priorityErr)
	allowed, err := controlAllowsWork(ctx, r.store, r.source, r.github.ReopenIssue, r.admitter.TrustedAccount)
	if err != nil || !allowed || priorityErr != nil {
		return after, errors.Join(cleanupErr, err)
	}
	return after, errors.Join(cleanupErr, r.admit(ctx, cfg, open, record, app))
}

type scopeIssueKind struct {
	index    int
	kind     string
	excluded bool
}

func (r reconciler) admit(ctx context.Context, cfg target.Config, open []github.Issue, record controlRecord, app int64) error {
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
	for _, snapshot := range open {
		if record.skipsIssue(snapshot, app) {
			continue
		}
		// The list can still include a snapshot that a webhook invalidated.
		// The keyed read refreshes it before its labels and links affect admission.
		issue, err := r.source.Issue(ctx, snapshot.Number)
		if errors.Is(err, github.ErrNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read open issue #%d: %w", snapshot.Number, err)
		}
		if issue.State != "OPEN" || record.skipsIssue(issue, app) {
			continue
		}
		if cfg.Scope.Milestone != "" && issue.Milestone.Title == cfg.Scope.Milestone {
			milestone = issue.Milestone.Number
		}
		admitted, err := r.admitter.IssueAdmitted(ctx, issue, cfg.Work.ReadyLabel)
		if err != nil {
			return fmt.Errorf("check cached admission of issue #%d: %w", issue.Number, err)
		}
		item, err := r.store.Get(ctx, controlplane.IssueKey(issue.Number))
		if err != nil {
			return err
		}
		entry, blockers, foreign := OrderEntry(cfg, repository, issue)
		foreignBlockers[issue.Number] = foreign
		kind, excluded := issueKind(cfg, issue)
		issueKinds[issue.Number] = scopeIssueKind{index: len(scopeIssues), kind: kind, excluded: excluded}
		skipped := slices.ContainsFunc(slices.Collect(maps.Keys(issue.Labels)), func(label string) bool { return strings.EqualFold(label, skipLabel) })
		scopeIssues = append(scopeIssues, issues.ScopeIssue{
			Number: issue.Number, Milestone: issue.Milestone.Number, Selected: entry.Selected,
			Admitted: admitted, Skipped: skipped, InFlight: item.Revision != 0,
			TopPriority: entry.Priority > 0 && entry.Priority == order.TopPriority, Blockers: blockers,
		})
		order.Open = append(order.Open, entry)
		if len(blockers) != 0 {
			order.BlockedBy[issue.Number] = blockers
		}
	}

	selectBlockingSpikes(scopeIssues, order.Open, issueKinds)
	scoped := issues.Scope(scopeIssues, cfg.Scope.Milestone != "", milestone)
	for i, issue := range scopeIssues {
		_, inScope := slices.BinarySearch(scoped.Admissible, issue.Number)
		// Apply the supported issue selection to milestone blockers too. Any
		// blocker outside this repository leaves the issue waiting.
		if !inScope || !issue.Selected || issue.InFlight || foreignBlockers[issue.Number] {
			continue
		}
		ready, err := r.blockersMerged(ctx, issue.Blockers, record)
		if err != nil {
			return err
		}
		order.Open[i].Ready = ready
	}

	for _, ranked := range controlplane.WorkOrder(order) {
		material, err := r.admitter.IssueMaterial(ctx, ranked.Number, cfg.Work.ReadyLabel)
		if err != nil {
			return fmt.Errorf("refresh admission of issue #%d: %w", ranked.Number, err)
		}
		if !material.Admitted {
			continue
		}
		// Write returns false once the admit checkpoint exists. Revision zero
		// fences creation, so a concurrent or earlier WorkItem without that
		// checkpoint returns ErrConflict and counts as already admitted.
		_, err = r.store.Write(ctx, controlplane.IssueKey(ranked.Number), controlplane.Change{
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
// Scope and the readiness checks still decide which selected issues can start.
func selectBlockingSpikes(scopeIssues []issues.ScopeIssue, orderIssues []controlplane.OrderIssue, issueKinds map[int]scopeIssueKind) {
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
			if !open || seen[n] || blocker.excluded || (blocker.kind != "spike" && blocker.kind != "design") {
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
}

func issueKind(cfg target.Config, issue github.Issue) (kind string, excluded bool) {
	facts := cfg.Labels.Read(slices.Collect(maps.Keys(issue.Labels)), issue.Type)
	return facts.Kind, facts.Excluded
}

// OrderEntry derives the work order's issue facts and local dependency edges.
// Foreign blockers prevent admission but cannot raise a local issue's rank.
func OrderEntry(cfg target.Config, repository string, issue github.Issue) (entry controlplane.OrderIssue, blockers []int, foreign bool) {
	kind, excluded := issueKind(cfg, issue)
	priority := cfg.Priority.Rank(issue.FieldValues[cfg.Priority.Field])
	selected := !excluded && (kind == "task" || (kind == "design" && priority > 0))
	for _, ref := range issue.BlockedBy {
		if strings.EqualFold(ref.Repository, repository) {
			blockers = append(blockers, ref.Number)
		} else {
			foreign = true
		}
	}
	return controlplane.OrderIssue{Number: issue.Number, Priority: priority, Selected: selected}, blockers, foreign
}

func (r reconciler) blockersMerged(ctx context.Context, numbers []int, record controlRecord) (bool, error) {
	for _, n := range numbers {
		if record.skipsNumber(n) {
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
