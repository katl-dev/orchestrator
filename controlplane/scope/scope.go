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
)

const (
	interval  = time.Minute
	skipLabel = "kindling/skip"
)

type issueSource interface {
	OpenIssues() []github.Issue
	Issue(context.Context, int) (github.Issue, error)
}

type issueAdmitter interface {
	IssueAdmitted(context.Context, github.Issue, string) (bool, error)
	IssueMaterial(context.Context, int, string) (admission.Material, error)
}

type reconciler struct {
	store    *controlplane.Store
	source   issueSource
	admitter issueAdmitter
}

// NewController creates the repository-wide WorkItem admission controller.
func NewController(store *controlplane.Store, cache *github.Cache, admitter *admission.Admitter) (*controlplane.Controller, error) {
	return newController(store, cache, admitter)
}

func newController(store *controlplane.Store, source issueSource, admitter issueAdmitter) (*controlplane.Controller, error) {
	r := reconciler{store: store, source: source, admitter: admitter}
	return controlplane.NewController(store, controlplane.Scope, interval, r.reconcile)
}

func (r reconciler) reconcile(ctx context.Context, _ controlplane.Key) (time.Duration, error) {
	cfg, _, ok := r.store.Target()
	if !ok {
		return interval, nil
	}
	repository := r.store.Identity().Repository
	open := r.source.OpenIssues()
	scopeIssues := make([]issues.ScopeIssue, 0, len(open))
	order := controlplane.OrderInput{
		Open:        make([]controlplane.OrderIssue, 0, len(open)),
		BlockedBy:   make(map[int][]int),
		TopPriority: cfg.Labels.TopPriority(),
	}
	foreignBlockers := make(map[int]bool)
	var milestone int
	for _, snapshot := range open {
		// The list can still include a snapshot that a webhook invalidated.
		// The keyed read refreshes it before its labels and links affect admission.
		issue, err := r.source.Issue(ctx, snapshot.Number)
		if errors.Is(err, github.ErrNotFound) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("read open issue #%d: %w", snapshot.Number, err)
		}
		if issue.State != "OPEN" {
			continue
		}
		if cfg.Scope.Milestone != "" && issue.Milestone.Title == cfg.Scope.Milestone {
			milestone = issue.Milestone.Number
		}
		admitted, err := r.admitter.IssueAdmitted(ctx, issue, cfg.Work.ReadyLabel)
		if err != nil {
			return 0, fmt.Errorf("check cached admission of issue #%d: %w", issue.Number, err)
		}
		item, err := r.store.Get(ctx, controlplane.IssueKey(issue.Number))
		if err != nil {
			return 0, err
		}
		labels := slices.Collect(maps.Keys(issue.Labels))
		facts := cfg.Labels.Read(labels, issue.Type)
		selected := !facts.Excluded && (facts.Kind == "task" || (facts.Kind == "design" && facts.Priority > 0))
		skipped := slices.ContainsFunc(labels, func(label string) bool { return strings.EqualFold(label, skipLabel) })
		var blockers []int
		for _, ref := range issue.BlockedBy {
			if strings.EqualFold(ref.Repository, repository) {
				blockers = append(blockers, ref.Number)
			} else {
				foreignBlockers[issue.Number] = true
			}
		}
		scopeIssues = append(scopeIssues, issues.ScopeIssue{
			Number: issue.Number, Milestone: issue.Milestone.Number, Selected: selected,
			Admitted: admitted, Skipped: skipped, InFlight: item.Revision != 0,
			TopPriority: facts.Priority > 0 && facts.Priority == order.TopPriority, Blockers: blockers,
		})
		order.Open = append(order.Open, controlplane.OrderIssue{Number: issue.Number, Priority: facts.Priority, Selected: selected})
		if len(blockers) != 0 {
			order.BlockedBy[issue.Number] = blockers
		}
	}

	scoped := issues.Scope(scopeIssues, cfg.Scope.Milestone != "", milestone)
	for i, issue := range scopeIssues {
		_, inScope := slices.BinarySearch(scoped.Admissible, issue.Number)
		// Apply the supported issue selection to milestone blockers too. Any
		// blocker outside this repository leaves the issue waiting.
		if !inScope || !issue.Selected || issue.InFlight || foreignBlockers[issue.Number] {
			continue
		}
		ready, err := r.blockersMerged(ctx, issue.Blockers)
		if err != nil {
			return 0, err
		}
		order.Open[i].Ready = ready
	}

	for _, ranked := range controlplane.WorkOrder(order) {
		material, err := r.admitter.IssueMaterial(ctx, ranked.Number, cfg.Work.ReadyLabel)
		if err != nil {
			return 0, fmt.Errorf("refresh admission of issue #%d: %w", ranked.Number, err)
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
			return 0, fmt.Errorf("admit issue #%d: %w", ranked.Number, err)
		}
	}
	return interval, nil
}

func (r reconciler) blockersMerged(ctx context.Context, numbers []int) (bool, error) {
	for _, n := range numbers {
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
