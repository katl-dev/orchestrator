package controlplane

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

// Reject recording a second reset when a client retries after a restart.
func TestResetCountersPersistsRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	store := openStore(t, path)
	ctx := t.Context()
	key := IssueKey(123)
	writeChange(t, store, key, Change{Phase: "held", Cause: "admitted"})
	if _, err := store.GrantAttempt(ctx, Grant{WorkItem: key.ID, Role: "planner"}); err != nil {
		t.Fatal(err)
	}
	first, err := store.ResetCounters(ctx, 123, "reset-1")
	if err != nil || first.Sequence == 0 || first.Generation != 1 || first.At.IsZero() {
		t.Fatalf("first reset = %+v, %v", first, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = reopenStore(t, path, "o/r")
	var queued []Key
	t.Cleanup(store.Subscribe(func(key Key) { queued = append(queued, key) }))
	repeated, err := store.ResetCounters(ctx, 123, "reset-1")
	if err != nil || repeated != first {
		t.Fatalf("repeat = %+v, %v, want %+v", repeated, err, first)
	}
	if len(queued) != 0 {
		t.Fatalf("repeat queued %v", queued)
	}
	if _, err := store.ResetCounters(ctx, 124, "reset-1"); !errors.Is(err, ErrUnknownWorkItem) {
		t.Fatalf("reset of unknown item = %v", err)
	}
	second, err := store.ResetCounters(ctx, 123, "reset-2")
	if err != nil || second.Sequence <= first.Sequence {
		t.Fatalf("new key = %+v, %v, want sequence after %d", second, err, first.Sequence)
	}
	if !slices.Equal(queued, []Key{key}) {
		t.Fatalf("queued %v, want %v once", queued, key)
	}

	resets, err := store.CounterResets(ctx, 123)
	if err != nil || !slices.Equal(resets, []CounterReset{first, second}) {
		t.Fatalf("resets = %+v, %v", resets, err)
	}
	events, err := store.Events(ctx, key)
	if err != nil || len(events) != 3 {
		t.Fatalf("events = %+v, %v, want admission and two resets", events, err)
	}
	for i, reset := range resets {
		event := events[i+1]
		if event.Cause != "counters reset" || event.From != "held" || event.To != "held" ||
			event.Sequence != reset.Sequence || !event.RecordedAt.Equal(reset.At) {
			t.Fatalf("reset event = %+v for %+v", event, reset)
		}
	}
	row, err := store.Get(ctx, key)
	if err != nil || row.Phase != "held" || row.Revision != 1 {
		t.Fatalf("WorkItem row = %+v, %v, want original revision and phase", row, err)
	}
}
