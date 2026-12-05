package controlplane

import (
	"path/filepath"
	"slices"
	"testing"
)

func openStore(t *testing.T, path string) *Store {
	t.Helper()
	store, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func writeChange(t *testing.T, store *Store, key Key, change Change) {
	t.Helper()
	if changed, err := store.Write(t.Context(), key, change); !changed || err != nil {
		t.Fatalf("write %v = (%t, %v), want a committed change", key, changed, err)
	}
}

type phaseEvent struct {
	from, to, cause string
}

func assertPhases(t *testing.T, store *Store, key Key, want []phaseEvent) {
	t.Helper()
	// Observe the persisted events independently of the store's write result.
	rows, err := store.db.QueryContext(t.Context(), `
		SELECT from_phase, to_phase, cause, recorded_at
		FROM events WHERE kind = ? AND resource_id = ? ORDER BY sequence
	`, key.Kind, key.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()

	var events []phaseEvent
	for rows.Next() {
		var event phaseEvent
		var recordedAt int64
		if err := rows.Scan(&event.from, &event.to, &event.cause, &recordedAt); err != nil {
			t.Fatal(err)
		}
		if recordedAt <= 0 {
			t.Fatalf("event %+v has no timestamp", event)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(events, want) {
		t.Fatalf("phase events = %+v, want %+v", events, want)
	}
}

// Separate commits could leave the resource advanced or the step recorded
// even though the corresponding event could not be appended.
func TestStoreRollsBackPhaseAndCheckpointWhenEventFails(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	ctx := t.Context()
	var mode string
	if err := store.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal mode = (%q, %v), want wal", mode, err)
	}

	key := Key{Kind: WorkItem, ID: "42"}
	writeChange(t, store, key, Change{Phase: "ready", Cause: "admitted"})
	if _, err := store.db.ExecContext(ctx, `
		CREATE TRIGGER reject_event BEFORE INSERT ON events
		BEGIN SELECT RAISE(ABORT, 'event rejected'); END
	`); err != nil {
		t.Fatal(err)
	}
	change := Change{ExpectedRevision: 1, Phase: "checking", Cause: "check requested", Step: "request check for abc"}
	if changed, err := store.Write(ctx, key, change); changed || err == nil {
		t.Fatalf("write with event failure = (%t, %v), want error", changed, err)
	}

	state, err := store.Get(ctx, key)
	if err != nil || state.Revision != 1 || state.Phase != "ready" {
		t.Fatalf("resource after failed write = (%+v, %v), want ready at revision 1", state, err)
	}
	if recorded, err := store.StepRecorded(ctx, key, change.Step); recorded || err != nil {
		t.Fatalf("checkpoint after failed write = (%t, %v), want absent", recorded, err)
	}
	assertPhases(t, store, key, []phaseEvent{{"", "ready", "admitted"}})
}
