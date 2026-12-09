package controlplane

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/measures"
)

func uploadLease(t *testing.T) (*Leases, LeaseGrant) {
	t.Helper()
	leases, _ := testLeases(t)
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}, Slots: map[string]int{"agent": 1}})
	return leases, oneGrant(t, syncRunner(t, leases, "a", SyncReport{FreeSlots: map[string]int{"agent": 1}}))
}

func uploadEvents(sequences ...int64) []AttemptEvent {
	var events []AttemptEvent
	for _, sequence := range sequences {
		events = append(events, AttemptEvent{Sequence: sequence, Kind: agent.EventUsage, Data: []byte(`{"Kind":"usage"}`)})
	}
	return events
}

func TestRecordEventsStoresEachSequenceOnce(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	for _, batch := range []struct {
		sequences []int64
		end       int64
	}{
		{[]int64{1, 2, 3}, 3},
		{[]int64{2, 3, 4, 5}, 5},
		{[]int64{1, 2, 3}, 5},
	} {
		if end, err := leases.RecordEvents(ctx, "a", lease.ID, lease.Generation, uploadEvents(batch.sequences...)); err != nil || end != batch.end {
			t.Fatalf("record %v = end %d, want %d (error %v)", batch.sequences, end, batch.end, err)
		}
	}
	for _, sequences := range [][]int64{{7, 8}, {6, 8}, {5, 5}} {
		if _, err := leases.RecordEvents(ctx, "a", lease.ID, lease.Generation, uploadEvents(sequences...)); !errors.Is(err, ErrUploadGap) {
			t.Fatalf("records %v returned %v, want ErrUploadGap", sequences, err)
		}
	}
	got, err := leases.store.AttemptEvents(ctx, lease.ID)
	if want := uploadEvents(1, 2, 3, 4, 5); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("stored events = %+v, want %+v (error %v)", got, want, err)
	}
}

func TestRecordLogAppendsOnlyUnseenBytes(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	for _, chunk := range []struct {
		offset int64
		data   string
		want   string
	}{
		{0, "abc", "abc"},
		{0, "abcdef", "abcdef"},
		{2, "cdefgh", "abcdefgh"},
		{0, "abc", "abcdefgh"},
	} {
		end, err := leases.RecordLog(ctx, "a", lease.ID, lease.Generation, chunk.offset, []byte(chunk.data))
		if err != nil || end != int64(len(chunk.want)) {
			t.Fatalf("record %q at %d = end %d (error %v)", chunk.data, chunk.offset, end, err)
		}
		if log, err := leases.store.AttemptLog(ctx, lease.ID); err != nil || string(log) != chunk.want {
			t.Fatalf("stored log = %q, want %q (error %v)", log, chunk.want, err)
		}
	}
	if _, err := leases.RecordLog(ctx, "a", lease.ID, lease.Generation, 20, []byte("gap")); !errors.Is(err, ErrUploadGap) {
		t.Fatalf("log gap returned %v, want ErrUploadGap", err)
	}
}

func TestUploadsRequireLeaseHolder(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	for _, caller := range []struct {
		runner     string
		generation int64
	}{
		{"b", lease.Generation},
		{"a", lease.Generation + 1},
	} {
		_, events := leases.RecordEvents(ctx, caller.runner, lease.ID, caller.generation, uploadEvents(1))
		_, log := leases.RecordLog(ctx, caller.runner, lease.ID, caller.generation, 0, []byte("stderr"))
		_, usage := leases.RecordUsage(ctx, caller.runner, lease.ID, caller.generation, UsageSnapshot{Sequence: 1})
		for _, err := range []error{events, log, usage} {
			if !errors.Is(err, ErrNotHolder) {
				t.Fatalf("upload from %+v returned %v, want ErrNotHolder", caller, err)
			}
		}
	}
	events, eventErr := leases.store.AttemptEvents(ctx, lease.ID)
	log, logErr := leases.store.AttemptLog(ctx, lease.ID)
	record := checkAttempt(t, leases, lease.ID, measures.StateOpen)
	if eventErr != nil || logErr != nil || len(events) != 0 || len(log) != 0 || record.UsageSequence != 0 {
		t.Fatalf("rejected uploads left records: events=%v (%v), log=%q (%v), usage sequence=%d", events, eventErr, log, logErr, record.UsageSequence)
	}
}

func TestRecordUsageKeepsHighestOpenSnapshotAndPreservesResult(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	var changes []Key
	defer leases.store.Subscribe(func(key Key) { changes = append(changes, key) })()
	want := UsageSnapshot{
		Sequence: 2, Usage: map[string]agent.Tokens{"m": {Input: 12}},
		Compactions: 1, CompactionsObserved: true, LoadsObserved: true,
		Loads: map[agent.LoadKind]map[string]agent.Tokens{agent.LoadStart: {"m": {Input: 11}}},
	}
	if held, err := leases.RecordUsage(ctx, "a", lease.ID, lease.Generation, want); err != nil || held != 2 {
		t.Fatalf("record newer snapshot = (%d, %v), want (2, nil)", held, err)
	}
	if held, err := leases.RecordUsage(ctx, "a", lease.ID, lease.Generation, UsageSnapshot{Sequence: 1}); err != nil || held != 2 {
		t.Fatalf("record older snapshot = (%d, %v), want (2, nil)", held, err)
	}
	if want := []Key{{Kind: Attempt, ID: lease.ID}}; !slices.Equal(changes, want) {
		t.Fatalf("usage notifications = %v, want one for committed usage: %v", changes, want)
	}
	record := checkAttempt(t, leases, lease.ID, measures.StateOpen)
	if record.UsageSequence != 2 || !reflect.DeepEqual(record.Usage, want.Usage) ||
		record.Compactions != 1 || !record.CompactionsObserved || !record.LoadsObserved || !reflect.DeepEqual(record.Loads, want.Loads) {
		t.Fatalf("held usage = %+v, want snapshot %+v", record, want)
	}
	report := AttemptReport{ID: lease.ID, Generation: lease.Generation}
	answer := syncRunner(t, leases, "a", SyncReport{Attempts: []AttemptReport{report}})
	if len(answer.UsageSequences) != 1 || answer.UsageSequences[lease.ID] != 2 {
		t.Fatalf("sync usage sequences = %v, want %s:2", answer.UsageSequences, lease.ID)
	}

	report.Result = &AttemptResult{Outcome: measures.OutcomeDone, UsageSequence: 3, UsageFinal: true, Usage: map[string]agent.Tokens{"m": {Input: 13}}}
	answer = syncRunner(t, leases, "a", SyncReport{Attempts: []AttemptReport{report}})
	if answer.UsageSequences[lease.ID] != 3 {
		t.Fatalf("sync usage sequences = %v, want %s:3", answer.UsageSequences, lease.ID)
	}
	if held, err := leases.RecordUsage(ctx, "a", lease.ID, lease.Generation, UsageSnapshot{Sequence: 4}); err != nil || held != 3 {
		t.Fatalf("record snapshot after end = (%d, %v), want (3, nil)", held, err)
	}
	record = checkAttempt(t, leases, lease.ID, measures.StateEnded)
	if record.UsageSequence != 3 || !record.UsageFinal || !reflect.DeepEqual(record.Usage, report.Result.Usage) {
		t.Fatalf("ended usage changed after snapshot: %+v", record)
	}

	// Events and logs can still be recorded for an ended attempt.
	if _, err := leases.RecordEvents(ctx, "a", lease.ID, lease.Generation, uploadEvents(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := leases.RecordLog(ctx, "a", lease.ID, lease.Generation, 0, []byte("late log")); err != nil {
		t.Fatal(err)
	}
	events, err := leases.store.AttemptEvents(ctx, lease.ID)
	if err != nil || len(events) != 1 || !slices.Equal(events[0].Data, uploadEvents(1)[0].Data) {
		t.Fatalf("ended attempt events = %+v (error %v)", events, err)
	}
}
