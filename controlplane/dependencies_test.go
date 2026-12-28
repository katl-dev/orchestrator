package controlplane

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// Reject checking the graph before starting the transaction. The newer resync
// arrives after admission has reached the store's single connection.
func TestAdmitIssueChecksGraphAtCommit(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "seter.db"))
	const number = 42
	key := IssueKey(number)
	change := Change{Phase: "admitted", Cause: "ready", Step: "admit"}
	generation := store.DependencyGraphGeneration()
	if !store.ReplaceDependencies(generation, nil) {
		t.Fatal("could not publish the initial graph")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	held, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback() }()

	type result struct {
		committed bool
		err       error
	}
	done := make(chan result, 1)
	waitCount := store.db.Stats().WaitCount
	go func() {
		committed, err := store.AdmitIssue(ctx, number, generation, change)
		done <- result{committed, err}
	}()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for store.db.Stats().WaitCount == waitCount {
		select {
		case got := <-done:
			t.Fatalf("AdmitIssue returned before waiting for the connection: %+v", got)
		case <-ctx.Done():
			t.Fatal("AdmitIssue did not wait for the connection")
		case <-ticker.C:
		}
	}
	store.AwaitDependencyGraph()
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.committed || got.err != nil {
			t.Fatalf("AdmitIssue = (%t, %v), want (false, nil)", got.committed, got.err)
		}
	case <-ctx.Done():
		t.Fatal("AdmitIssue did not return after the connection was released")
	}
	if item, err := store.Get(t.Context(), key); err != nil || item.Revision != 0 {
		t.Fatalf("WorkItem after refusal = (%+v, %v), want absent", item, err)
	}
	if recorded, err := store.StepRecorded(t.Context(), key, change.Step); err != nil || recorded {
		t.Fatalf("admit checkpoint after refusal = (%t, %v), want absent", recorded, err)
	}
	assertPhases(t, store, key, nil)
}

// Reject checking only the generation or only the dependency wait, and any
// refusal that leaves a checkpoint and prevents a later admission.
func TestAdmitIssueRequiresCurrentClearGraph(t *testing.T) {
	const number = 42
	change := Change{Phase: "admitted", Cause: "ready", Step: "admit"}
	for _, tc := range []struct {
		name      string
		supersede bool
		pending   bool
		facts     map[int]DependencyFact
	}{
		{name: "old generation", supersede: true},
		{name: "pending graph", pending: true},
		{name: "open blocker", facts: map[int]DependencyFact{number: {Waiting: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openStore(t, filepath.Join(t.TempDir(), "seter.db"))
			store.AwaitDependencyGraph()
			generation := store.DependencyGraphGeneration()
			if tc.supersede {
				store.AwaitDependencyGraph()
			}
			current := store.DependencyGraphGeneration()
			if !tc.pending && !store.ReplaceDependencies(current, tc.facts) {
				t.Fatal("could not publish the test graph")
			}
			if committed, err := store.AdmitIssue(t.Context(), number, generation, change); err != nil || committed {
				t.Fatalf("AdmitIssue on stale or waiting graph = (%t, %v), want (false, nil)", committed, err)
			}
			if !store.ReplaceDependencies(current, nil) {
				t.Fatal("could not publish the clear graph")
			}
			if committed, err := store.AdmitIssue(t.Context(), number, current, change); err != nil || !committed {
				t.Fatalf("AdmitIssue on current clear graph = (%t, %v), want (true, nil)", committed, err)
			}
		})
	}
}
