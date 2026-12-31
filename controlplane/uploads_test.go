package controlplane

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/internal/apitransport"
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

func TestRecordWorldCallChunks(t *testing.T) {
	// Reject replacing chunks, appending repeated bytes, returning incomplete
	// calls, and ordering by arrival instead of call number.
	leases, lease := uploadLease(t)
	ctx := t.Context()
	large := apitransport.WorldCall{Number: 2, RawRequest: bytes.Repeat([]byte("x"), apitransport.MaxMessageSize)}
	small := apitransport.WorldCall{Number: 1, Kind: "user"}
	encode := func(call apitransport.WorldCall) []byte {
		t.Helper()
		data, err := json.Marshal(call)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	big, little := encode(large), encode(small)
	record := func(number, size, offset int64, data []byte, want int64) {
		t.Helper()
		end, err := leases.RecordWorldCall(ctx, "a", lease.ID, lease.Generation, number, size, offset, data)
		if err != nil || end != want {
			t.Fatalf("call %d at %d: end = %d, want %d (error %v)", number, offset, end, want, err)
		}
	}
	size := int64(len(big))
	const chunk = 256 << 10
	record(2, size, 0, big[:chunk], chunk)
	if calls, err := leases.store.AttemptWorldCalls(ctx, lease.ID); err != nil || len(calls) != 0 {
		t.Fatalf("partial world call returned %d calls (error %v)", len(calls), err)
	}
	for _, tc := range []struct {
		generation, size, offset int64
		data                     []byte
		want                     error
	}{
		{lease.Generation, size, chunk + 1, big[:1], ErrUploadGap},
		{lease.Generation, size + 1, 0, big[:1], ErrUploadGap},
		{lease.Generation, size, chunk, big, ErrUploadGap},
		{lease.Generation + 1, size, chunk, big[chunk : chunk+1], ErrNotHolder},
	} {
		if _, err := leases.RecordWorldCall(ctx, "a", lease.ID, tc.generation, 2, tc.size, tc.offset, tc.data); !errors.Is(err, tc.want) {
			t.Fatalf("invalid world call chunk returned %v, want %v", err, tc.want)
		}
	}
	// Overlap the stored prefix and append its unseen suffix.
	record(2, size, chunk/2, big[chunk/2:2*chunk], 2*chunk)
	for offset := int64(2 * chunk); offset < size; offset += chunk {
		end := min(offset+chunk, size)
		record(2, size, offset, big[offset:end], end)
	}
	record(1, int64(len(little)), 0, little, int64(len(little)))
	record(3, 2, 0, []byte("{"), 1)
	for offset := int64(0); offset < size; offset += chunk {
		record(2, size, offset, big[offset:min(offset+chunk, size)], size)
	}
	record(1, int64(len(little)), 0, little, int64(len(little)))
	calls, err := leases.store.AttemptWorldCalls(ctx, lease.ID)
	if err != nil || len(calls) != 2 || !bytes.Equal(encode(calls[0]), little) || !bytes.Equal(encode(calls[1]), big) {
		t.Fatalf("stored calls = %d, want two whole calls in order (error %v)", len(calls), err)
	}
	record(3, 2, 1, []byte("!"), 2)
	if _, err := leases.store.AttemptWorldCalls(ctx, lease.ID); err == nil {
		t.Fatal("reader accepted a malformed complete call")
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
		_, files := leases.RecordRoundFiles(ctx, caller.runner, lease.ID, caller.generation, 1, map[string][]byte{"f": []byte("x")})
		result := leases.RecordResult(ctx, caller.runner, lease.ID, caller.generation, AttemptResult{Outcome: measures.OutcomeDone})
		for _, err := range []error{events, log, usage, files, result} {
			if !errors.Is(err, ErrNotHolder) {
				t.Fatalf("upload from %+v returned %v, want ErrNotHolder", caller, err)
			}
		}
	}
	events, eventErr := leases.store.AttemptEvents(ctx, lease.ID)
	log, logErr := leases.store.AttemptLog(ctx, lease.ID)
	files, filesErr := leases.store.AttemptRoundFiles(ctx, lease.ID)
	record := checkAttempt(t, leases, lease.ID, measures.StateOpen)
	if eventErr != nil || logErr != nil || filesErr != nil || len(events) != 0 || len(log) != 0 || len(files) != 0 || record.UsageSequence != 0 {
		t.Fatalf("rejected uploads left records: events=%v (%v), log=%q (%v), files=%v (%v), usage sequence=%d",
			events, eventErr, log, logErr, files, filesErr, record.UsageSequence)
	}
}

func TestRecordUsageKeepsHighestOpenSnapshotAndPreservesResult(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	var changes []Key
	defer leases.store.Subscribe(func(key Key) { changes = append(changes, key) })()
	want := UsageSnapshot{
		Sequence:            2,
		Usage:               map[string]agent.Tokens{"m": {Input: 12}},
		Compactions:         1,
		CompactionsObserved: true,
		LoadsObserved:       true,
		Loads:               map[agent.LoadKind]map[string]agent.Tokens{agent.LoadStart: {"m": {Input: 11}}},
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

// Reject repricing previously seen models, late pricing of an unpriced model,
// and recording rates from a duplicate or out-of-order snapshot.
func TestRecordUsageFixesRatesAtFirstObservation(t *testing.T) {
	leases, _ := testLeases(t)
	prices := map[string]agent.Price{"a": {Input: 1}, "b": {Input: 2}, "d": {Input: 4}}
	leases.cfg.Rate = func(_ Grant, model string) (agent.Price, bool) {
		price, ok := prices[model]
		return price, ok
	}
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author", Rates: map[string]agent.Price{"a": prices["a"]}}, Slots: map[string]int{"agent": 1}})
	lease := oneGrant(t, syncRunner(t, leases, "a", SyncReport{FreeSlots: map[string]int{"agent": 1}}))
	ctx := t.Context()
	wantRates := map[string]agent.Price{"a": {Input: 1}, "b": {Input: 2}}
	checkRates := func() {
		t.Helper()
		record := checkAttempt(t, leases, lease.ID, measures.StateOpen)
		if !maps.Equal(record.Rates, wantRates) {
			t.Fatalf("rates = %v, want %v", record.Rates, wantRates)
		}
	}
	prices["a"] = agent.Price{Input: 10}
	first := UsageSnapshot{
		Sequence: 2,
		Usage: map[string]agent.Tokens{
			"a": {Input: 1_000_000},
			"b": {Input: 1_000_000},
			"c": {Input: 1_000_000},
		},
	}
	if held, err := leases.RecordUsage(ctx, "a", lease.ID, lease.Generation, first); err != nil || held != 2 {
		t.Fatalf("first snapshot = (%d, %v), want (2, nil)", held, err)
	}
	checkRates()
	prices["b"] = agent.Price{Input: 20}
	prices["c"] = agent.Price{Input: 30}
	if held, err := leases.RecordUsage(ctx, "a", lease.ID, lease.Generation, first); err != nil || held != 2 {
		t.Fatalf("repeated snapshot = (%d, %v), want (2, nil)", held, err)
	}
	for _, seq := range []int64{1, 2} {
		ignored := UsageSnapshot{Sequence: seq, Usage: map[string]agent.Tokens{"d": {Input: 1_000_000}}}
		if held, err := leases.RecordUsage(ctx, "a", lease.ID, lease.Generation, ignored); err != nil || held != 2 {
			t.Fatalf("ignored snapshot = (%d, %v), want (2, nil)", held, err)
		}
	}
	checkRates()
	second := UsageSnapshot{
		Sequence: 3,
		Usage: map[string]agent.Tokens{
			"a": {Input: 1_000_000},
			"b": {Input: 2_000_000},
			"c": {Input: 2_000_000},
		},
	}
	if held, err := leases.RecordUsage(ctx, "a", lease.ID, lease.Generation, second); err != nil || held != 3 {
		t.Fatalf("next snapshot = (%d, %v), want (3, nil)", held, err)
	}
	checkRates()
	result := AttemptResult{Outcome: measures.OutcomeDone, UsageSequence: 4, UsageFinal: true, Usage: second.Usage}
	if err := leases.RecordResult(ctx, "a", lease.ID, lease.Generation, result); err != nil {
		t.Fatal(err)
	}
	record := checkAttempt(t, leases, lease.ID, measures.StateEnded)
	if !maps.Equal(record.Rates, wantRates) {
		t.Fatalf("final rates = %v, want %v", record.Rates, wantRates)
	}
	if spend, reasons := measures.Spend(record.Measure(), nil); spend != 5 || !slices.Equal(reasons, []measures.Reason{measures.ReasonUnpriced}) {
		t.Fatalf("spend = %v, reasons = %v, want 5 and unpriced", spend, reasons)
	}
}

// Reject recording rates only on snapshots, and repricing a repeated final result.
func TestRecordResultFixesRatesWithoutSnapshot(t *testing.T) {
	leases, lease := uploadLease(t)
	prices := map[string]agent.Price{"b": {Input: 2}}
	leases.cfg.Rate = func(_ Grant, model string) (agent.Price, bool) {
		price, ok := prices[model]
		return price, ok
	}
	ctx := t.Context()
	result := AttemptResult{
		Outcome:       measures.OutcomeDone,
		UsageSequence: 1,
		UsageFinal:    true,
		Usage: map[string]agent.Tokens{
			"b": {Input: 1_000_000},
			"c": {Input: 1_000_000},
		},
	}
	if err := leases.RecordResult(ctx, "a", lease.ID, lease.Generation, result); err != nil {
		t.Fatal(err)
	}
	wantRates := map[string]agent.Price{"b": {Input: 2}}
	record := checkAttempt(t, leases, lease.ID, measures.StateEnded)
	if !maps.Equal(record.Rates, wantRates) {
		t.Fatalf("final rates = %v, want %v", record.Rates, wantRates)
	}
	prices["b"] = agent.Price{Input: 20}
	prices["c"] = agent.Price{Input: 30}
	if err := leases.RecordResult(ctx, "a", lease.ID, lease.Generation, result); err != nil {
		t.Fatal(err)
	}
	if again := checkAttempt(t, leases, lease.ID, measures.StateEnded); !reflect.DeepEqual(again, record) {
		t.Fatalf("repeated result changed attempt: %+v, want %+v", again, record)
	}
}

func TestRecordRoundFilesStoresEachRoundOnce(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	round1 := map[string][]byte{"failure.md": []byte("first"), "ruled-out": []byte("a")}
	if end, err := leases.RecordRoundFiles(ctx, "a", lease.ID, lease.Generation, 1, round1); err != nil || end != 1 {
		t.Fatalf("record round 1 = (%d, %v), want (1, nil)", end, err)
	}
	// A repeat keeps the first bytes, even when the repeat differs or adds names.
	repeat := map[string][]byte{"failure.md": []byte("second"), "extra": []byte("x")}
	if end, err := leases.RecordRoundFiles(ctx, "a", lease.ID, lease.Generation, 1, repeat); err != nil || end != 1 {
		t.Fatalf("repeat round 1 = (%d, %v), want (1, nil)", end, err)
	}
	round2 := map[string][]byte{"summary.md": []byte("compacted")}
	if end, err := leases.RecordRoundFiles(ctx, "a", lease.ID, lease.Generation, 2, round2); err != nil || end != 2 {
		t.Fatalf("record round 2 = (%d, %v), want (2, nil)", end, err)
	}
	if end, err := leases.RecordRoundFiles(ctx, "a", lease.ID, lease.Generation, 1, round1); err != nil || end != 2 {
		t.Fatalf("late repeat of round 1 = (%d, %v), want (2, nil)", end, err)
	}
	for _, round := range []int64{0, 4} {
		if _, err := leases.RecordRoundFiles(ctx, "a", lease.ID, lease.Generation, round, round1); !errors.Is(err, ErrUploadGap) {
			t.Fatalf("round %d returned %v, want ErrUploadGap", round, err)
		}
	}
	got, err := leases.store.AttemptRoundFiles(ctx, lease.ID)
	want := map[int64]map[string][]byte{1: round1, 2: round2}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("stored round files = %v, want %v (error %v)", got, want, err)
	}
}

// Reject accepting a hole or changing a result when its upload repeats.
func TestRecordCommandResultRequiresContiguousNumbers(t *testing.T) {
	leases, lease := uploadLease(t)
	record := func(result CommandResult) (int64, error) {
		return leases.RecordCommandResult(t.Context(), "a", lease.ID, lease.Generation, result)
	}
	first := CommandResult{Number: 1, Name: "prepare", Outcome: "passed", MachineDigest: "first"}
	second := CommandResult{Number: 2, Name: "check-1", Outcome: "failed", ExitStatus: 1, MachineDigest: "second", Host: true}
	if _, err := record(second); !errors.Is(err, ErrUploadGap) {
		t.Fatalf("record before predecessor returned %v, want ErrUploadGap", err)
	}
	for _, result := range []CommandResult{first, second} {
		if end, err := record(result); err != nil || end != result.Number {
			t.Fatalf("record %+v = (%d, %v), want end %d", result, end, err, result.Number)
		}
	}
	repeat := first
	repeat.MachineDigest = "other"
	repeat.Host = true
	if end, err := record(repeat); err != nil || end != second.Number {
		t.Fatalf("repeat first result = (%d, %v), want end %d", end, err, second.Number)
	}
	if got, err := leases.store.CommandResults(t.Context(), lease.ID); err != nil || !slices.Equal(got, []CommandResult{first, second}) {
		t.Fatalf("stored commands = %+v (error %v), want %+v and %+v", got, err, first, second)
	}
}

// Reject adding a column that CREATE TABLE IF NOT EXISTS cannot add to an existing store.
func TestCommandResultHostModeWithExistingStore(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.db")
	store := openStore(t, path)
	if err := store.RecordTarget([]byte(leaseTestTarget), "config"); err != nil {
		t.Fatal(err)
	}
	leases := NewLeases(store, LeaseConfig{})
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}, Slots: map[string]int{"agent": 1}})
	lease := oneGrant(t, syncRunner(t, leases, "a", SyncReport{FreeSlots: map[string]int{"agent": 1}}))

	if _, err := store.db.ExecContext(ctx, `
		DROP TABLE IF EXISTS attempt_host_command_results;
		DROP TABLE attempt_command_results;
		CREATE TABLE attempt_command_results (
			attempt_id TEXT NOT NULL,
			number INTEGER NOT NULL CHECK (number >= 1),
			name TEXT NOT NULL,
			outcome TEXT NOT NULL,
			exit_status INTEGER NOT NULL,
			machine_digest TEXT NOT NULL,
			recorded_at INTEGER NOT NULL,
			PRIMARY KEY (attempt_id, number)
		);
	`); err != nil {
		t.Fatal(err)
	}
	first := CommandResult{Number: 1, Name: "prepare", Outcome: "passed", MachineDigest: "first"}
	if _, err := store.db.ExecContext(ctx, "INSERT INTO attempt_command_results VALUES (?, ?, ?, ?, ?, ?, ?)",
		lease.ID, first.Number, first.Name, first.Outcome, first.ExitStatus, first.MachineDigest, leases.cfg.Now().UnixNano()); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := reopenStore(t, path, "o/r")
	leases = NewLeases(reopened, LeaseConfig{})
	second := CommandResult{Number: 2, Name: "host-check", Outcome: "passed", MachineDigest: "second", Host: true}
	if end, err := leases.RecordCommandResult(ctx, "a", lease.ID, lease.Generation, second); err != nil || end != second.Number {
		t.Fatalf("record host command result = (%d, %v), want (%d, nil)", end, err, second.Number)
	}
	if got, err := reopened.CommandResults(ctx, lease.ID); err != nil || !slices.Equal(got, []CommandResult{first, second}) {
		t.Fatalf("stored commands = %+v (error %v), want %+v and %+v", got, err, first, second)
	}
}

func TestRecordResultEndsTheAttemptOnce(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	first := AttemptResult{
		Outcome:       measures.OutcomeDone,
		Usage:         map[string]agent.Tokens{"m": {Input: 7}},
		UsageSequence: 3,
		Body:          json.RawMessage(`{"status":"done"}`),
	}
	if err := leases.RecordResult(ctx, "a", lease.ID, lease.Generation, first); err != nil {
		t.Fatal(err)
	}
	record := checkAttempt(t, leases, lease.ID, measures.StateEnded)
	if string(record.Result) != `{"status":"done"}` || record.UsageSequence != 3 || record.Outcome != measures.OutcomeDone {
		t.Fatalf("stored result = %+v, want the uploaded result", record)
	}
	second := AttemptResult{Outcome: measures.OutcomeFailed, UsageSequence: 9, Body: json.RawMessage(`{"status":"other"}`)}
	if err := leases.RecordResult(ctx, "a", lease.ID, lease.Generation, second); err != nil {
		t.Fatal(err)
	}
	if again := checkAttempt(t, leases, lease.ID, measures.StateEnded); !reflect.DeepEqual(again, record) {
		t.Fatalf("repeated result changed the attempt: %+v, want %+v", again, record)
	}
}

func TestRecordResultConsumesDemand(t *testing.T) {
	leases, lease := uploadLease(t)
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", Role: "author"}, Slots: map[string]int{"agent": 1}})
	if err := leases.RecordResult(t.Context(), "a", lease.ID, lease.Generation, AttemptResult{Outcome: measures.OutcomeDone}); err != nil {
		t.Fatal(err)
	}
	if answer := syncRunner(t, leases, "a", SyncReport{FreeSlots: map[string]int{"agent": 1}}); len(answer.Granted) != 0 {
		t.Fatalf("demand repeated during the lease survived its result: %+v", answer.Granted)
	}
}

func TestRecordRoundFilesKeepsAnEmptyFile(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	files := map[string][]byte{"empty": nil, "failure.md": []byte("red")}
	if end, err := leases.RecordRoundFiles(ctx, "a", lease.ID, lease.Generation, 1, files); err != nil || end != 1 {
		t.Fatalf("record round with an empty file = (%d, %v), want (1, nil)", end, err)
	}
	got, err := leases.store.AttemptRoundFiles(ctx, lease.ID)
	empty, held := got[1]["empty"]
	if err != nil || !held || len(empty) != 0 || string(got[1]["failure.md"]) != "red" {
		t.Fatalf("stored round = %v (error %v), want the empty and the nonempty file", got, err)
	}
}

// A diagnostic read must not load the full stream, return continuation
// references, or lose the sequence and omission markers of screened events.
func TestAttemptEvidenceBoundedSuffix(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	// Seed an older store so opening its schema must index existing events.
	if _, err := leases.store.db.ExecContext(ctx, "DROP INDEX attempt_events_evidence"); err != nil {
		t.Fatal(err)
	}
	events := []AttemptEvent{
		{1, agent.EventSession, []byte(`{"Session":"private-session"}`)},
		{2, agent.EventResult, []byte(`{"Result":"old"}`)},
		{3, agent.EventResult, append(append([]byte(`{"Result":"`), bytes.Repeat([]byte("x"), 4*AttemptEvidenceLimit)...), []byte(`"}`)...)},
		{4, agent.EventUsage, []byte(`{"Usage":"irrelevant"}`)},
		{5, agent.EventResult, []byte(`{"Kind":"result","Redacted":"credential"}`)},
		{6, agent.EventEnd, append(append([]byte(`{"Kind":"end","End":"done","Session":"private-session","Resume":"private-resume`), bytes.Repeat([]byte("s"), AttemptEvidenceLimit)...), []byte(`"}`)...)},
		{7, apitransport.EventTerminal, []byte(`{"cause":"validation_refused","problems":[{"path":"result","message":"invalid"}]}`)},
	}
	for _, batch := range [][]AttemptEvent{events, events[4:], events} {
		if end, err := leases.RecordEvents(ctx, "a", lease.ID, lease.Generation, batch); err != nil || end != 7 {
			t.Fatalf("record events = %d, %v", end, err)
		}
	}
	if _, err := leases.RecordLog(ctx, "a", lease.ID, lease.Generation, 0, []byte("private-stderr")); err != nil {
		t.Fatal(err)
	}
	if err := leases.RecordResult(ctx, "a", lease.ID, lease.Generation, AttemptResult{
		Outcome: measures.OutcomeFailed,
		Body:    json.RawMessage(events[2].Data),
		Session: "private-result-session",
	}); err != nil {
		t.Fatal(err)
	}
	if err := initialize(ctx, leases.store.db, nil); err != nil {
		t.Fatal(err)
	}
	limitEvidenceRead(t, leases.store)
	evidence, err := leases.store.AttemptEvidence(ctx, lease.ID)
	if err != nil || evidence.Cause != apitransport.CauseRefusal || !evidence.Truncated ||
		evidence.Unavailable || evidence.LastSequence != 7 || len(evidence.Events) != 5 {
		t.Fatalf("evidence = %+v, %v", evidence, err)
	}
	var size int
	for i, want := range []int64{2, 3, 5, 6, 7} {
		event := evidence.Events[i]
		if event.Sequence != want || bytes.Contains(event.Data, []byte("private")) {
			t.Fatalf("event = %+v, want sequence %d without private data", event, want)
		}
		size += len(event.Data)
	}
	if size > AttemptEvidenceLimit || !bytes.Contains(evidence.Events[1].Data, []byte("Truncated")) ||
		!bytes.Contains(evidence.Events[2].Data, []byte("Redacted")) ||
		!bytes.Contains(evidence.Events[3].Data, []byte("done")) {
		t.Fatalf("evidence lost omission or end information: %+v", evidence)
	}
}

func TestAttemptEvidenceUnavailableAndExpired(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	evidence, err := leases.store.AttemptEvidence(ctx, lease.ID)
	if err != nil || !evidence.Unavailable || len(evidence.Events) != 0 {
		t.Fatalf("missing evidence = %+v, %v", evidence, err)
	}
	if _, err := leases.store.ExpireAttempt(ctx, lease.ID); err != nil {
		t.Fatal(err)
	}
	evidence, err = leases.store.AttemptEvidence(ctx, lease.ID)
	if err != nil || evidence.Cause != apitransport.CauseLease || !evidence.Unavailable {
		t.Fatalf("expired attempt evidence = %+v, %v", evidence, err)
	}
}

func TestAttemptEvidenceStopsAtByteBound(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	data := append(append([]byte(`{"Result":"`), bytes.Repeat([]byte("x"), 1024)...), []byte(`"}`)...)
	var events []AttemptEvent
	for i := int64(1); i <= 100; i++ {
		events = append(events, AttemptEvent{Sequence: i, Kind: agent.EventResult, Data: data})
	}
	if end, err := leases.RecordEvents(ctx, "a", lease.ID, lease.Generation, events); err != nil || end != 100 {
		t.Fatalf("upload end = %d, %v", end, err)
	}
	evidence, err := leases.store.AttemptEvidence(ctx, lease.ID)
	if err != nil || evidence.Unavailable || !evidence.Truncated ||
		len(evidence.Events) == 0 || len(evidence.Events) >= len(events) ||
		evidence.Events[len(evidence.Events)-1].Sequence != 100 {
		t.Fatalf("bounded evidence = %+v, %v", evidence, err)
	}
	size := 0
	for i, event := range evidence.Events {
		size += len(event.Data)
		if i > 0 && event.Sequence != evidence.Events[i-1].Sequence+1 {
			t.Fatalf("noncontiguous evidence at sequence %d", event.Sequence)
		}
	}
	if size > AttemptEvidenceLimit {
		t.Fatalf("evidence holds %d bytes, want at most %d", size, AttemptEvidenceLimit)
	}
}

func TestAttemptEvidenceRetainsCauseWhenComplaintExceedsBound(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	report, err := json.Marshal(apitransport.TerminalReport{
		Cause: apitransport.CauseRefusal,
		Problems: []apitransport.ValidationProblem{{
			Path:    "field",
			Message: string(bytes.Repeat([]byte("x"), 2*AttemptEvidenceLimit)),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	events := []AttemptEvent{
		{1, agent.EventResult, []byte(`{"Result":{}}`)},
		{2, agent.EventEnd, []byte(`{"End":"done"}`)},
		{3, apitransport.EventTerminal, report},
	}
	if _, err := leases.RecordEvents(ctx, "a", lease.ID, lease.Generation, events); err != nil {
		t.Fatal(err)
	}
	limitEvidenceRead(t, leases.store)
	evidence, err := leases.store.AttemptEvidence(ctx, lease.ID)
	if err != nil || evidence.Cause != apitransport.CauseRefusal || !evidence.Truncated ||
		len(evidence.Events) != 3 || !bytes.Contains(evidence.Events[2].Data, []byte("Truncated")) {
		t.Fatalf("oversized refusal evidence = %+v, %v", evidence, err)
	}
}

func TestAttemptEvidenceOldFailedResultWithoutReport(t *testing.T) {
	leases, lease := uploadLease(t)
	ctx := t.Context()
	body := []byte(`"` + strings.Repeat("x", 4*AttemptEvidenceLimit) + `"`)
	if err := leases.RecordResult(ctx, "a", lease.ID, lease.Generation, AttemptResult{Outcome: measures.OutcomeFailed, Body: body}); err != nil {
		t.Fatal(err)
	}
	limitEvidenceRead(t, leases.store)
	evidence, err := leases.store.AttemptEvidence(ctx, lease.ID)
	if err != nil || evidence.Cause != apitransport.CauseUnavailable || !evidence.Unavailable {
		t.Fatalf("missing terminal report evidence = %+v, %v", evidence, err)
	}
}

// The store uses one SQLite connection. Reading any oversized blob, including
// within SQLite to evaluate a JSON function, must fail after this limit is set.
func limitEvidenceRead(t *testing.T, store *Store) {
	t.Helper()
	conn, err := store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, limitErr := sqlite.Limit(conn, sqlite3.SQLITE_LIMIT_LENGTH, AttemptEvidenceLimit)
	if err := errors.Join(limitErr, conn.Close()); err != nil {
		t.Fatal(err)
	}
}
