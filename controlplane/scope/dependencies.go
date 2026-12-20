package scope

import (
	"crypto/sha256"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/issues"
)

// publishDependencies walks all open local vertices, including those Scope
// cannot work. Only selected vertices can be representatives.
func (r reconciler) publishDependencies(view scopeView, holds []decisions.HoldView) {
	graph := make(map[int][]int, len(view.issues))
	selected := make(map[int]bool)
	facts := make(map[int]controlplane.DependencyFact)
	for _, issue := range view.issues {
		graph[issue.Number] = nil
		_, inScope := slices.BinarySearch(view.selected, issue.Number)
		selected[issue.Number] = issue.Selected && inScope
	}
	for _, issue := range view.issues {
		for _, b := range issue.Blockers {
			if _, open := graph[b]; open {
				graph[issue.Number] = append(graph[issue.Number], b)
			}
		}
		if len(graph[issue.Number]) != 0 {
			facts[issue.Number] = controlplane.DependencyFact{Waiting: true, Selected: selected[issue.Number]}
		}
	}

	for _, cycle := range issues.FindStalls(nil, graph, nil).Cycles {
		representative := 0
		for _, member := range cycle.Members {
			facts[member] = controlplane.DependencyFact{Waiting: true, Selected: selected[member], Cycle: cycle}
			if representative == 0 && selected[member] {
				representative = member
			}
		}
		if representative == 0 {
			continue
		}
		// An already recorded cycle hold belongs to its original issue even
		// if selection or the component's edges change during escalation.
		active := false
		generation := 0
		for _, hold := range holds {
			if hold.Category == decisions.HoldDependencyCycle && hold.Number == representative && hold.Phase == string(decisions.Released) {
				generation++
			}
			if hold.PreventsCycleHold(representative, cycle.Members) {
				active = true
			}
		}
		if !active {
			fact := facts[representative]
			fact.Raise = fmt.Sprintf("%x-%d", sha256.Sum256(fmt.Appendf(nil, "%v", cycle.Edges)), generation)
			facts[representative] = fact
		}
	}
	r.store.ReplaceDependencies(facts)
}
