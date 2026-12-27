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

// AwaitDependencyGraph fences older collections before a resync is published.
func (s *Store) AwaitDependencyGraph() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dependencyGeneration++
	s.dependencyPending = true
}

// DependencyGraphGeneration is captured before reading the resynced cache.
func (s *Store) DependencyGraphGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dependencyGeneration
}

// DependencyGraphPending reports whether the latest observation is due.
func (s *Store) DependencyGraphPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dependencyPending
}

// DependencyWaiting reads the pending flag and blocker fact together.
func (s *Store) DependencyWaiting(number int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dependencyWaitingLocked(number)
}

func (s *Store) dependencyWaitingLocked(number int) bool {
	return s.dependencyPending || s.dependencies[number].Waiting
}

// ReplaceDependencies publishes a complete read-only graph if its resync is
// still current. It wakes selected issues on every pass, even before admission.
func (s *Store) ReplaceDependencies(generation uint64, facts map[int]DependencyFact) bool {
	s.mu.Lock()
	if generation != s.dependencyGeneration {
		s.mu.Unlock()
		return false
	}
	previous := s.dependencies
	s.dependencies = facts
	s.dependencyPending = false
	s.mu.Unlock()
	var keys []Key
	for n, fact := range facts {
		if fact.Selected || !reflect.DeepEqual(fact, previous[n]) {
			keys = append(keys, IssueKey(n))
		}
	}
	for n := range previous {
		if _, ok := facts[n]; !ok {
			keys = append(keys, IssueKey(n))
		}
	}
	s.Requeue(keys...)
	return true
}
