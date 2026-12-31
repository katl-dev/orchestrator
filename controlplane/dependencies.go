package controlplane

import (
	"context"
	"reflect"
	"slices"

	"github.com/katl-dev/orchestrator/issues"
)

// DependencyFact is the derived, read-only view of an open issue's graph.
// Raise identifies the component's selected representative and its release generation.
type DependencyFact struct {
	Waiting  bool
	Selected bool
	Cycle    issues.Cycle[int]
	Raise    string
	// The rest of the graph observation serves the issue status projection.
	Title, Kind                   string
	Open, Admitted, Skipped, Held bool
	OpenBlockers                  []int
	InheritsFrom                  []int
}

// Dependencies returns the last complete Scope observation for this issue.
func (s *Store) Dependencies(number int) DependencyFact {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dependencies[number]
}

// AdmitIssue commits admission only while Scope's graph generation is current
// and the issue has no dependency wait. False without error means the step was
// already recorded or the graph no longer supports admission. A later Scope
// pass decides again.
func (s *Store) AdmitIssue(ctx context.Context, number int, generation uint64, change Change) (bool, error) {
	return s.write(ctx, IssueKey(number), change, func() bool {
		waiting, _ := s.dependencyWaitLocked(number)
		return generation == s.dependencyGeneration && !waiting
	})
}

// WriteIfDependencyRaise is like Write, with a no-op if the graph is pending
// or the issue's published raise no longer matches cause at commit.
func (s *Store) WriteIfDependencyRaise(ctx context.Context, key Key, change Change, number int, cause string) (bool, error) {
	return s.write(ctx, key, change, func() bool {
		return cause != "" && !s.dependencyPending && s.dependencies[number].Raise == cause
	})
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
	waiting, _ := s.DependencyWait(number)
	return waiting
}

// DependencyWait also reports whether the wait comes solely from the pending
// resync, with no blocker in the last complete graph.
func (s *Store) DependencyWait(number int) (waiting, pendingOnly bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dependencyWaitLocked(number)
}

func (s *Store) dependencyWaitLocked(number int) (waiting, pendingOnly bool) {
	blocked := s.dependencies[number].Waiting
	return blocked || s.dependencyPending, !blocked && s.dependencyPending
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

// PublishWorkOrder replaces the last complete order while its graph is current.
func (s *Store) PublishWorkOrder(generation uint64, order []Ranked) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation != s.dependencyGeneration {
		return false
	}
	s.workOrder = make([]Ranked, len(order))
	copy(s.workOrder, order)
	return true
}

// WorkOrder returns a snapshot and whether Scope has ever published one.
func (s *Store) WorkOrder() ([]Ranked, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.workOrder), s.workOrder != nil
}
