package scope

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/issues"
)

// publishDependencies walks all open local vertices, including those Scope
// cannot work. Only selected vertices can be representatives.
func (r reconciler) publishDependencies(generation uint64, view scopeView, holds []decisions.HoldView) bool {
	graph := make(map[int][]int, len(view.Issues))
	facts := make(map[int]controlplane.DependencyFact)
	for _, issue := range view.Issues {
		graph[issue.Number] = nil
	}
	repository := r.store.Identity().Repository
	held := decisions.ActiveHoldIssues(holds)
	heldBranches := make(map[string]bool)
	for _, pr := range r.source.OpenPRs() {
		if !pr.IsCrossRepository && issues.HasLabel(slices.Values(pr.Labels), issues.ActionNeededLabel) {
			heldBranches[pr.HeadRef] = true
		}
	}
	for _, issue := range view.Issues {
		for _, b := range issue.Blockers {
			if _, open := graph[b]; open {
				graph[issue.Number] = append(graph[issue.Number], b)
			}
		}
		n := issue.Number
		snapshot := view.Snapshots[n]
		fact := controlplane.DependencyFact{
			Waiting:      len(graph[n]) != 0,
			Selected:     view.Selected[n],
			Title:        snapshot.Title,
			Kind:         issue.Kind,
			Open:         true,
			Admitted:     issue.Admitted,
			Skipped:      issue.Skipped,
			Held:         issue.Held || held[n] || heldBranches[r.branch(n)] || issues.HasLabel(maps.Keys(snapshot.Labels), issues.ActionNeededLabel),
			OpenBlockers: graph[n],
		}
		// Follow ordinary issues too, since their children still inherit
		// the blockers of an open epic farther up the chain.
		for ref, seen := snapshot.Parent, map[int]bool{n: true}; ref.Number != 0 && strings.EqualFold(ref.Repository, repository) && !seen[ref.Number]; {
			seen[ref.Number] = true
			parent, open := view.Snapshots[ref.Number]
			if !open {
				break
			}
			if strings.EqualFold(parent.Type, issues.EpicType) {
				fact.InheritsFrom = append(fact.InheritsFrom, ref.Number)
			}
			ref = parent.Parent
		}
		facts[n] = fact
	}

	for _, cycle := range issues.FindStalls(nil, graph, nil).Cycles {
		representative := 0
		for _, member := range cycle.Members {
			fact := facts[member]
			fact.Waiting, fact.Cycle = true, cycle
			facts[member] = fact
			if representative == 0 && view.Selected[member] {
				representative = member
			}
		}
		if representative == 0 {
			continue
		}
		// An already recorded cycle hold belongs to its original issue even
		// if selection or the component's edges change during escalation.
		active := false
		releases := 0
		for _, hold := range holds {
			if hold.Category == decisions.HoldDependencyCycle && hold.Number == representative && hold.Phase == string(decisions.Released) {
				releases++
			}
			if hold.PreventsCycleHold(representative, cycle.Members) {
				active = true
			}
		}
		if !active {
			fact := facts[representative]
			fact.Raise = fmt.Sprintf("%d-%x-%d", representative, sha256.Sum256(fmt.Appendf(nil, "%v", cycle.Edges)), releases)
			facts[representative] = fact
		}
	}
	return r.store.ReplaceDependencies(generation, facts)
}
