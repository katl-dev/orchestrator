// Package selection derives the issue graph shared by Scope and Release.
package selection

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/target"
)

// SkipLabel excludes an issue from automated planning and admission.
const SkipLabel = issues.ToolPrefix + "/skip"

type issueSource interface {
	Issue(context.Context, int) (github.Issue, error)
}

type issueAdmitter interface {
	IssueAdmitted(context.Context, github.Issue, string) (bool, error)
	TrustedAccount(context.Context, int64) (bool, error)
}

// View holds the facts and graph selection before any milestone narrowing.
// Issues and Order.Open have corresponding entries.
type View struct {
	Issues    []issues.ScopeIssue
	Order     controlplane.OrderInput
	Foreign   map[int]bool
	Selected  map[int]bool
	Milestone int
	Snapshots map[int]github.Issue
}

// Collect reads the open issues and derives selection, hold and ordering facts.
func Collect(ctx context.Context, cfg target.Config, repository string, open []github.Issue, source issueSource, admitter issueAdmitter, record control.Record, app int64, skipRelease func(github.Issue) bool) (View, error) {
	scopeIssues := make([]issues.ScopeIssue, 0, len(open))
	indexes := make(map[int]int, len(open))
	order := controlplane.OrderInput{
		Open:        make([]controlplane.OrderIssue, 0, len(open)),
		BlockedBy:   make(map[int][]int),
		TopPriority: cfg.Priority.TopRank(),
	}
	foreignBlockers := make(map[int]bool)
	snapshots := make(map[int]github.Issue, len(open))
	var milestone int
	for _, snapshot := range open {
		// The list can still include a snapshot that a webhook invalidated.
		// Refresh every vertex before its labels and links affect the graph.
		issue, err := source.Issue(ctx, snapshot.Number)
		if errors.Is(err, github.ErrNotFound) {
			continue
		}
		if err != nil {
			return View{}, fmt.Errorf("read open issue #%d: %w", snapshot.Number, err)
		}
		if issue.State != "OPEN" {
			continue
		}
		snapshots[issue.Number] = issue
		if cfg.Scope.Milestone != "" && issue.Milestone.Title == cfg.Scope.Milestone {
			milestone = issue.Milestone.Number
		}
		labels := slices.Collect(maps.Keys(issue.Labels))
		facts := cfg.Labels.Read(labels, issue.Type)
		entry, blockers, foreign := orderEntry(cfg, repository, issue, facts)
		foreignBlockers[issue.Number] = foreign
		indexes[issue.Number] = len(scopeIssues)
		skipped := control.SkipsIssue(record, issue, app) || skipRelease(issue) || facts.Excluded || slices.ContainsFunc(labels, func(label string) bool { return issues.SameLabel(label, SkipLabel) })
		admitted := false
		if !skipped {
			admitted, err = admitter.IssueAdmitted(ctx, issue, cfg.Work.ReadyLabel)
			if err != nil {
				return View{}, fmt.Errorf("check cached admission of issue #%d: %w", issue.Number, err)
			}
		}
		held, err := control.Held(ctx, issue, admitter.TrustedAccount)
		if err != nil {
			return View{}, fmt.Errorf("attribute hold on issue #%d: %w", issue.Number, err)
		}
		entry.Selected = entry.Selected && admitted && !skipped
		scopeIssues = append(scopeIssues, issues.ScopeIssue{
			Number:      issue.Number,
			Kind:        facts.Kind,
			Milestone:   issue.Milestone.Number,
			Selected:    entry.Selected,
			Admitted:    admitted,
			Skipped:     skipped,
			Held:        held,
			TopPriority: entry.Priority > 0 && entry.Priority == order.TopPriority,
			Blockers:    blockers,
		})
		order.Open = append(order.Open, entry)
		if len(blockers) != 0 {
			order.BlockedBy[issue.Number] = blockers
		}
	}

	return View{
		Issues:    scopeIssues,
		Order:     order,
		Foreign:   foreignBlockers,
		Milestone: milestone,
		Selected:  selectBlockingSpikes(scopeIssues, order.Open, indexes),
		Snapshots: snapshots,
	}, nil
}

// selectBlockingSpikes extends selection through eligible open design and spike blockers.
// It returns graph selection, including design blockers that do not gain admission.
func selectBlockingSpikes(scopeIssues []issues.ScopeIssue, orderIssues []controlplane.OrderIssue, indexes map[int]int) map[int]bool {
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
			index, open := indexes[n]
			if !open || seen[n] {
				continue
			}
			issue := &scopeIssues[index]
			if (issue.Kind != "spike" && issue.Kind != "design") || !issue.Admitted || issue.Skipped {
				continue
			}
			seen[n] = true
			if issue.Kind == "spike" {
				issue.Selected = true
				orderIssues[index].Selected = true
			}
			walk = append(walk, index)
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
	progress := controlplane.ReadyToImplement
	if facts.Kind == "task" && (!facts.NoPlan || issues.HasLabel(maps.Keys(issue.Labels), cfg.Risk.Label)) {
		progress = controlplane.NeedsPlan
	}
	for _, ref := range issue.BlockedBy {
		if strings.EqualFold(ref.Repository, repository) {
			blockers = append(blockers, ref.Number)
		} else {
			foreign = true
		}
	}
	return controlplane.OrderIssue{Number: issue.Number, Priority: priority, Selected: selected, Progress: progress}, blockers, foreign
}
