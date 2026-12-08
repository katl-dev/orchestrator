package controlplane

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func runController(t *testing.T, controller *Controller) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		controller.Run(ctx)
	}()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("controller did not stop")
		}
	}
	t.Cleanup(stop)
	return stop
}

func receive[T any](t *testing.T, results <-chan T) T {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reconcile")
		var zero T
		return zero
	}
}

// An unconditional enqueue after Write would wake the controller even when
// the snapshot is unchanged. A queue without deduplication processes both
// notifications for the same pending key.
func TestControllerQueuesChanges(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	key := Key{Kind: WorkItem, ID: "42"}
	webhook := Key{Kind: WorkItem, ID: "webhook"}
	runner := Key{Kind: WorkItem, ID: "runner"}
	seen := make(chan Key, 8)
	controller, err := NewController(store, WorkItem, time.Hour, func(ctx context.Context, key Key) (time.Duration, error) {
		select {
		case seen <- key:
		case <-ctx.Done():
		}
		return 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	controller.Enqueue(webhook)
	controller.Enqueue(webhook)
	controller.Enqueue(runner)
	runController(t, controller)

	expect := func(want Key) {
		t.Helper()
		if got := receive(t, seen); got != want {
			t.Fatalf("reconciled %v, want %v", got, want)
		}
	}
	expect(webhook)
	expect(runner)

	phase := Change{Phase: "ready", Cause: "admitted"}
	writeChange(t, store, key, phase)
	expect(key)

	// Processing a second key establishes that the worker finished the first
	// before the unchanged snapshot and the next genuine update arrive.
	controller.Enqueue(runner)
	expect(runner)
	phase.ExpectedRevision = 1
	if changed, err := store.Write(t.Context(), key, phase); changed || err != nil {
		t.Fatalf("write of identical snapshot = (%t, %v), want no change", changed, err)
	}
	controller.Enqueue(runner)
	expect(runner)
	writeChange(t, store, key, Change{ExpectedRevision: 1, Phase: "ready", Data: []byte(`{"head":"abc"}`)})
	expect(key)
	controller.Enqueue(runner)
	expect(runner)
}

// A checkpoint held only in the queue or written after reconcile returns
// would repeat the step when the next process scans the database.
func TestControllerResumesAfterRecordedStep(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orchestrator.db")
	store := openStore(t, path)
	key := Key{Kind: WorkItem, ID: "42"}
	step := Change{ExpectedRevision: 1, Phase: "checking", Cause: "check requested", Step: "request check for abc"}
	writeChange(t, store, key, Change{Phase: "ready", Cause: "admitted"})

	firstResult := make(chan error, 1)
	first, err := NewController(store, WorkItem, time.Hour, func(ctx context.Context, key Key) (time.Duration, error) {
		changed, err := store.Write(ctx, key, step)
		if err == nil && !changed {
			err = fmt.Errorf("first execution did not record the step")
		}
		firstResult <- err
		// Stop after the persisted step, before the worker returns to the queue.
		<-ctx.Done()
		return 0, err
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := runController(t, first)
	if err := receive(t, firstResult); err != nil {
		t.Fatal(err)
	}
	stop()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := reopenStore(t, path, "o/r")
	resumed := make(chan error, 1)
	second, err := NewController(reopened, WorkItem, time.Hour, func(ctx context.Context, key Key) (time.Duration, error) {
		recorded, err := reopened.StepRecorded(ctx, key, step.Step)
		if err != nil {
			resumed <- err
			return 0, err
		}
		if !recorded {
			err := fmt.Errorf("controller would repeat step %q", step.Step)
			resumed <- err
			return 0, err
		}

		state, err := reopened.Get(ctx, key)
		if err == nil && state.Phase == "checking" {
			_, err = reopened.Write(ctx, key, Change{ExpectedRevision: state.Revision, Phase: "complete", Cause: "check passed"})
			resumed <- err
		}
		return 0, err
	})
	if err != nil {
		t.Fatal(err)
	}
	runController(t, second)
	if err := receive(t, resumed); err != nil {
		t.Fatal(err)
	}

	if changed, err := reopened.Write(t.Context(), key, step); changed || err != nil {
		t.Fatalf("replaying the recorded step = (%t, %v), want no change", changed, err)
	}
	assertPhases(t, reopened, key, []phaseEvent{
		{"", "ready", "admitted"},
		{"ready", "checking", "check requested"},
		{"checking", "complete", "check passed"},
	})
}

// Startup alone covers the first observation. Only a periodic resync can
// account for the second without a write, explicit enqueue or retry.
func TestControllerPeriodicallyResyncs(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	key := Key{Kind: Runner, ID: "laptop"}
	writeChange(t, store, key, Change{})
	seen := make(chan Key)
	controller, err := NewController(store, Runner, 20*time.Millisecond, func(ctx context.Context, key Key) (time.Duration, error) {
		select {
		case seen <- key:
		case <-ctx.Done():
		}
		return 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	runController(t, controller)
	for range 2 {
		if got := receive(t, seen); got != key {
			t.Fatalf("resynced %v, want %v", got, key)
		}
	}
}
