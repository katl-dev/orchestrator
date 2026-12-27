package scope

import (
	"crypto/sha256"
	"fmt"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/issues"
)

// publishDependencies walks all open local vertices, including those Scope
// cannot work. Only selected vertices can be representatives.
func (r reconciler) publishDependencies(generation uint64, view scopeView, holds []decisions.HoldView) bool {
	graph := make(map[int][]int, len(view.issues))
	facts := make(map[int]controlplane.DependencyFact)
	for _, issue := range view.issues {
		graph[issue.Number] = nil
	}
	for _, issue := range view.issues {
		for _, b := range issue.Blockers {
			if _, open := graph[b]; open {
				graph[issue.Number] = append(graph[issue.Number], b)
			}
		}
		waiting, selected := len(graph[issue.Number]) != 0, view.selected[issue.Number]
		if waiting || selected {
			facts[issue.Number] = controlplane.DependencyFact{Waiting: waiting, Selected: selected}
		}
	}

	for _, cycle := range issues.FindStalls(nil, graph, nil).Cycles {
		representative := 0
		for _, member := range cycle.Members {
			facts[member] = controlplane.DependencyFact{Waiting: true, Selected: view.selected[member], Cycle: cycle}
			if representative == 0 && view.selected[member] {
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
