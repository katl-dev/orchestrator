package controlplane

import (
	"reflect"

	"github.com/katl-dev/orchestrator/issues"
)

// DependencyFact is the derived, read-only view of an open issue's graph.
// Raise identifies the component's selected representative and its release generation.
type DependencyFact struct {
	Waiting  bool
	Selected bool
	Cycle    issues.Cycle[int]
	Raise    string
}

// Dependencies returns the last complete Scope observation for this issue.
func (s *Store) Dependencies(number int) DependencyFact {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dependencies[number]
}

// AwaitDependencyGraph is set when Scope starts, before delivery controllers
// can act on a restored WorkItem. The first complete observation clears it.
func (s *Store) AwaitDependencyGraph() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dependencyPending = true
}

// DependencyGraphPending reports whether Scope's initial observation is due.
func (s *Store) DependencyGraphPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dependencyPending
}

// ReplaceDependencies publishes a complete read-only graph at once. It wakes
// selected waiting issues on every pass and issues whose waiting facts changed,
// even before admission.
func (s *Store) ReplaceDependencies(facts map[int]DependencyFact) {
	s.mu.Lock()
	previous := s.dependencies
	s.dependencies = facts
	s.dependencyPending = false
	s.mu.Unlock()
	var keys []Key
	for n, fact := range facts {
		if fact.Waiting && fact.Selected || !reflect.DeepEqual(fact, previous[n]) {
			keys = append(keys, IssueKey(n))
		}
	}
	for n := range previous {
		if _, ok := facts[n]; !ok {
			keys = append(keys, IssueKey(n))
		}
	}
	s.Requeue(keys...)
}
