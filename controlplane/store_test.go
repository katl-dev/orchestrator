package controlplane

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func openStore(t *testing.T, path string) *Store {
	t.Helper()
	initStore(t, path, "o/r", false)
	return reopenStore(t, path, "o/r")
}

func initStore(t *testing.T, path, repository string, replace bool) InitResult {
	t.Helper()
	result, err := Init(t.Context(), path, repository, replace)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func reopenStore(t *testing.T, path, repository string) *Store {
	t.Helper()
	store, err := Open(t.Context(), path, repository)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// Scope and the spread pass need a wakeup for each newly accepted commit, even
// when its contents match the previous commit. Repeats and rejections leave the
// active commit alone.
func TestRecordTargetRequeuesRepositoryPassesOnNewCommit(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	var queued []Key
	t.Cleanup(store.Subscribe(func(key Key) { queued = append(queued, key) }))
	for _, tc := range []struct {
		commit, data string
		reject       bool
		want         []Key
	}{
		{commit: "c1", data: leaseTestTarget, want: []Key{ScopeKey, SpreadKey}},
		{commit: "c1", data: leaseTestTarget},
		{commit: "c2", reject: true},
		{commit: "c2", data: leaseTestTarget, want: []Key{ScopeKey, SpreadKey}},
	} {
		queued = nil
		if err := store.RecordTarget([]byte(tc.data), tc.commit); (err != nil) != tc.reject {
			t.Fatalf("RecordTarget at %s returned %v, want rejection=%t", tc.commit, err, tc.reject)
		}
		if !slices.Equal(queued, tc.want) {
			t.Fatalf("RecordTarget at %s queued %v, want %v", tc.commit, queued, tc.want)
		}
	}
}

// Rejects a spread pass that starts only once a WorkItem exists, or that
// learns of its lost or finished judgment from the next poll alone.
func TestSpreadPassWakesWithoutWorkItems(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	if _, err := store.Write(t.Context(), Key{Kind: Review, ID: "architecture/7/42"}, Change{Phase: "review", Data: []byte(`{}`), Cause: "test"}); err != nil {
		t.Fatal(err)
	}
	keys, err := store.resyncKeys(t.Context(), Review)
	if err != nil || !slices.Equal(keys, []Key{SpreadKey}) {
		t.Fatalf("resync keys = %v (error %v), want only the repository pass", keys, err)
	}
	wakeups := 0
	t.Cleanup(store.Subscribe(func(key Key) {
		if key == SpreadKey {
			wakeups++
		}
	}))
	for i, item := range []string{"7", SpreadWindowItem("end")} {
		attempt, err := store.GrantAttempt(t.Context(), Grant{WorkItem: item, Role: "reviewer"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ExpireAttempt(t.Context(), attempt.ID); err != nil {
			t.Fatal(err)
		}
		if wakeups != 2*i {
			t.Fatalf("attempts of %q woke the spread pass %d times, want %d", item, wakeups, 2*i)
		}
	}
}

func readStoreFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func writeStoreFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat %q = %v, want missing", path, err)
	}
}

func createSQLiteFile(t *testing.T, path, statement string) {
	t.Helper()
	db, err := openDatabase(path, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	_, execErr := db.ExecContext(t.Context(), statement)
	if err := errors.Join(execErr, db.Close()); err != nil {
		t.Fatal(err)
	}
}

// Rejected stores must keep their bytes and must never be created or moved by Open.
func TestOpenRejectsUnusableStore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, string)
		want  error
	}{
		{"missing", nil, ErrStoreMissing},
		{"zero length", func(t *testing.T, path string) { writeStoreFile(t, path, nil) }, ErrStoreEmpty},
		{"no tables", func(t *testing.T, path string) { createSQLiteFile(t, path, "VACUUM") }, ErrStoreEmpty},
		{"garbage", func(t *testing.T, path string) {
			writeStoreFile(t, path, bytes.Repeat([]byte("x"), 4096))
		}, ErrStoreUnreadable},
		{"legacy", func(t *testing.T, path string) {
			createSQLiteFile(t, path, "CREATE TABLE legacy (id INTEGER)")
		}, ErrStoreUninitialised},
		{"no record", func(t *testing.T, path string) {
			createSQLiteFile(t, path, "CREATE TABLE store_init (id INTEGER, store_id TEXT, repository TEXT, created_at INTEGER)")
		}, ErrStoreUninitialised},
		{"foreign", func(t *testing.T, path string) { initStore(t, path, "a/b", false) }, ErrStoreForeign},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "seter.db")
			var before []byte
			if tc.setup != nil {
				tc.setup(t, path)
				before = readStoreFile(t, path)
			}

			store, err := Open(t.Context(), path, "o/r")
			if store != nil {
				_ = store.Close()
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("Open = %v, want %v", err, tc.want)
			}
			if tc.setup == nil {
				requireMissing(t, path)
			} else if data := readStoreFile(t, path); !bytes.Equal(data, before) {
				t.Fatal("Open changed the file")
			}
			requireMissing(t, path+".replaced")
		})
	}
}

// Reading the initialisation record alone misses damage to later pages.
func TestOpenChecksDatabaseBeyondRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seter.db")
	store := openStore(t, path)
	payload := []byte(`"` + strings.Repeat("x", 1024) + `"`)
	for i := range 300 {
		writeChange(t, store, Key{Kind: WorkItem, ID: fmt.Sprint(i)}, Change{
			Phase: "ready", Cause: "admitted", Data: payload,
		})
	}
	var pageSize int
	if err := store.db.QueryRowContext(t.Context(), "PRAGMA page_size").Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	requireMissing(t, path+"-wal")

	full := readStoreFile(t, path)
	pages := len(full) / pageSize / 2
	damaged := full[:pages*pageSize]
	// Keep the header page count plausible so a shallow open can still read
	// the early record while the removed pages leave dangling references.
	binary.BigEndian.PutUint32(damaged[28:32], uint32(pages))
	writeStoreFile(t, path, damaged)
	db, err := openDatabase(path, "ro")
	if err != nil {
		t.Fatal(err)
	}
	var repository string
	err = db.QueryRowContext(t.Context(), "SELECT repository FROM store_init WHERE id = 1").Scan(&repository)
	if err := errors.Join(err, db.Close()); err != nil || repository != "o/r" {
		t.Fatalf("shallow read = %q, %v, want o/r", repository, err)
	}

	opened, err := Open(t.Context(), path, "o/r")
	if opened != nil {
		_ = opened.Close()
	}
	if !errors.Is(err, ErrStoreUnreadable) {
		t.Fatalf("Open = %v, want unreadable store", err)
	}
	if !bytes.Equal(readStoreFile(t, path), damaged) {
		t.Fatal("Open changed the damaged database")
	}
}

func TestOpenReportsPersistedStoreIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seter.db")
	writeStoreFile(t, path, nil)
	result := initStore(t, path, "o/r", false)
	store := reopenStore(t, path, "O/R")
	identity := store.Identity()
	if identity.StoreID == "" || identity.StoreID != result.Identity.StoreID ||
		identity.Repository != "o/r" || identity.CreatedAt.IsZero() ||
		!identity.LatestRecordedAt.Equal(identity.CreatedAt) || result.SetAside != "" {
		t.Fatalf("new store identity = %+v, init result = %+v", identity, result)
	}

	key := Key{Kind: WorkItem, ID: "42"}
	beforeWrite := time.Now()
	writeChange(t, store, key, Change{Phase: "ready", Cause: "admitted"})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = reopenStore(t, path, "o/r")
	resource, err := store.Get(t.Context(), key)
	if err != nil || resource.Revision != 1 || resource.Phase != "ready" {
		t.Fatalf("reopened resource = %+v, %v", resource, err)
	}
	identity = store.Identity()
	if identity.StoreID != result.Identity.StoreID || identity.LatestRecordedAt.Before(beforeWrite) {
		t.Fatalf("reopened store identity = %+v, want latest transaction at or after %v", identity, beforeWrite)
	}
}

// A new column on attempt_pushes would be absent from an existing store.
// Opening it must preserve its push history and let new reports add identities.
func TestOpenLegacyStoreKeepsPushesAndRecordsEnvironments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seter.db")
	store := openStore(t, path)
	id := grantAttempt(t, store, Grant{WorkItem: "A", Role: "implementer", WritesBranch: true, Branch: "wi-a"}).ID
	old := Push{AttemptID: id, Number: 1, Commit: "old", Kind: PushPassing}
	assertPushReport(t, store, old, PushPending, true)
	if _, err := store.db.ExecContext(t.Context(), "DROP TABLE commit_environments"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = reopenStore(t, path, "o/r")
	want := []PushRecord{{Push: old, Outcome: PushPending}}
	if pushes, err := store.Pushes(t.Context(), id); err != nil || !slices.Equal(pushes, want) {
		t.Fatalf("reopened pushes = (%+v, %v), want %+v", pushes, err, want)
	}
	assertCommitEnvironment(t, store, old.Commit, "")
	next := Push{AttemptID: id, Number: 2, Commit: "new", Kind: PushPassing, Environment: "checked-shell"}
	assertPushReport(t, store, next, PushPending, true)
	assertCommitEnvironment(t, store, next.Commit, next.Environment)
}

// Replace is for a held store and must leave its sidecars with the preserved copy.
func TestInitKeepsWorkingStoreAndReplacesHeldStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seter.db")
	aside := path + ".replaced"
	old := initStore(t, path, "a/b", false)
	for _, replace := range []bool{false, true} {
		if _, err := Init(t.Context(), path, "a/b", replace); !errors.Is(err, ErrStoreInUse) {
			t.Fatalf("Init working store (replace=%t) = %v, want store in use", replace, err)
		}
	}
	requireMissing(t, aside)
	original := readStoreFile(t, path)
	if _, err := Init(t.Context(), path, "c/d", false); !errors.Is(err, ErrStoreHeld) {
		t.Fatalf("Init foreign store = %v, want held store", err)
	}
	if !bytes.Equal(readStoreFile(t, path), original) {
		t.Fatal("refused Init changed the original store")
	}
	requireMissing(t, aside)

	wal := []byte("stale WAL")
	writeStoreFile(t, path+"-wal", wal)
	fresh := initStore(t, path, "c/d", true)
	if fresh.SetAside != aside || !bytes.Equal(readStoreFile(t, aside+"-wal"), wal) {
		t.Fatal("Init did not move the stale WAL alongside the set-aside store")
	}
	if data, err := os.ReadFile(path + "-wal"); bytes.Equal(data, wal) || err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("WAL at active path after replacement = %q, %v", data, err)
	}
	for _, store := range []struct {
		path       string
		repository string
		wantID     string
	}{
		{aside, "a/b", old.Identity.StoreID},
		{path, "c/d", fresh.Identity.StoreID},
	} {
		opened, err := Open(t.Context(), store.path, store.repository)
		if err != nil {
			t.Fatal(err)
		}
		if id := opened.Identity().StoreID; id != store.wantID {
			t.Errorf("store ID for %s = %q, want %q", store.repository, id, store.wantID)
		}
		if err := opened.Close(); err != nil {
			t.Fatal(err)
		}
	}

	shm := []byte("stale shared memory")
	writeStoreFile(t, aside+"-wal", wal)
	writeStoreFile(t, aside+"-shm", shm)
	initStore(t, path, "e/f", true)
	for suffix, previous := range map[string][]byte{"-wal": wal, "-shm": shm} {
		data, err := os.ReadFile(aside + suffix)
		if bytes.Equal(data, previous) || err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("set-aside %s after second replacement = %q, %v", suffix, data, err)
		}
	}
	if got := reopenStore(t, aside, "c/d").Identity().StoreID; got != fresh.Identity.StoreID {
		t.Fatalf("second replacement preserved %q, want %q", got, fresh.Identity.StoreID)
	}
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

// A list that mixes resource kinds or drops a key leaves controllers with the wrong work.
func TestListKeysOfOneKind(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "seter.db"))
	a := Key{Kind: Decision, ID: "a"}
	b := Key{Kind: Decision, ID: "b"}
	for _, key := range []Key{a, b, {Kind: Approval, ID: a.ID}} {
		writeChange(t, store, key, Change{Phase: "new", Cause: "created"})
	}

	keys, err := store.List(t.Context(), Decision)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(keys, func(a, b Key) int { return strings.Compare(a.ID, b.ID) })
	if !slices.Equal(keys, []Key{a, b}) {
		t.Fatalf("Decision keys = %v, want %v", keys, []Key{a, b})
	}
	keys, err = store.List(t.Context(), WorkItem)
	if err != nil || len(keys) != 0 {
		t.Fatalf("WorkItem keys = %v, %v", keys, err)
	}
}

// Rejects treating unstarted drafts as pending, duplicating keys, retaining
// stale entries after a rewrite, or backfilling only when the table is created.
func TestFilingKeysTracksStandingIssuesAndPendingCreations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seter.db")
	store := openStore(t, path)
	ctx := t.Context()
	a := Key{Kind: Filing, ID: "a"}
	b := Key{Kind: Filing, ID: "b"}
	c := Key{Kind: Filing, ID: "c"}
	d := Key{Kind: Filing, ID: "d"}
	for _, row := range []struct {
		key  Key
		data string
	}{
		{a, `{"drafts":{"a":{"standing":7}}}`},
		{b, `{"drafts":{"a":{"standing":9},"b":{"create":{"intent_at":"2026-10-01T12:00:00Z"}}}}`},
		{c, `{"drafts":{"a":{"standing":9},"b":{"create":{"intent_at":"0001-01-01T00:00:00Z"}}}}`},
		{d, `{"drafts":{"a":{"standing":9}}}`},
	} {
		writeChange(t, store, row.key, Change{Data: []byte(row.data)})
	}
	checkKeys := func(number int, want ...Key) {
		t.Helper()
		got, err := store.FilingKeys(ctx, number)
		slices.SortFunc(got, func(a, b Key) int { return strings.Compare(a.ID, b.ID) })
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("FilingKeys(%d) = %v, %v, want %v", number, got, err, want)
		}
	}
	checkKeys(7, a, b)
	checkKeys(9, b, c, d)
	writeChange(t, store, a, Change{
		ExpectedRevision: 1,
		Data:             []byte(`{"drafts":{"a":{"standing":8}}}`),
	})
	checkKeys(7, b)
	checkKeys(8, a, b)
	if _, err := store.db.ExecContext(ctx, "DELETE FROM filing_standing"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = reopenStore(t, path, "o/r")
	checkKeys(7, b)
	checkKeys(8, a, b)
	if _, err := store.FilingKeys(ctx, 0); err == nil {
		t.Fatal("FilingKeys(0) succeeded")
	}
}

// A snapshot reader or an ID-only event query cannot recover this history.
func TestEventsReadsOnlyOneResourceInOrder(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "seter.db"))
	key := Key{Kind: Decision, ID: "same"}
	writeChange(t, store, key, Change{Phase: "asked", Cause: "first"})
	writeChange(t, store, Key{Kind: Approval, ID: key.ID}, Change{Phase: "open", Cause: "unrelated"})
	writeChange(t, store, Key{Kind: Decision, ID: "other"}, Change{Phase: "asked", Cause: "unrelated"})
	writeChange(t, store, key, Change{ExpectedRevision: 1, Phase: "asked", Step: "posted"})
	writeChange(t, store, key, Change{ExpectedRevision: 2, Phase: "answered", Cause: "second"})

	events, err := store.Events(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	want := []Event{{To: "asked", Cause: "first"}, {From: "asked", To: "answered", Cause: "second"}}
	if len(events) != len(want) {
		t.Fatalf("events = %+v, want %+v", events, want)
	}
	for i, event := range events {
		if event.RecordedAt.IsZero() {
			t.Fatalf("event has no time: %+v", event)
		}
		if event.Sequence <= 0 || i > 0 && event.Sequence <= events[i-1].Sequence ||
			event.Kind != key.Kind || event.ResourceID != key.ID {
			t.Errorf("incorrect event identity or order: %+v", event)
		}
		event.RecordedAt = time.Time{}
		event.Sequence, event.Kind, event.ResourceID = 0, "", ""
		if event != want[i] {
			t.Errorf("event %d = %+v, want %+v", i, event, want[i])
		}
	}
	events, err = store.Events(t.Context(), Key{Kind: Decision, ID: "missing"})
	if err != nil || len(events) != 0 {
		t.Fatalf("missing key events = %v, %v", events, err)
	}
}

// The cursor excludes its own row, even when intervening events belong to other resources.
func TestEventsAfter(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "seter.db"))
	ctx := t.Context()
	first := Key{Kind: Decision, ID: "same"}
	for _, key := range []Key{first, {Kind: Approval, ID: first.ID}, {Kind: Decision, ID: "other"}} {
		writeChange(t, store, key, Change{Phase: "new", Cause: "created"})
	}
	writeChange(t, store, first, Change{ExpectedRevision: 1, Phase: "answered", Cause: "maintainer"})

	events, err := store.EventsAfter(ctx, "", "", 0, 0)
	if err != nil || len(events) != 4 {
		t.Fatalf("all events = %v, %v, want four events", events, err)
	}
	for _, tc := range []struct {
		name  string
		kind  Kind
		id    string
		after int64
		limit int
		want  []Event
	}{
		{name: "exclusive cursor", after: events[1].Sequence, want: events[2:]},
		{name: "limit", after: events[1].Sequence, limit: 1, want: events[2:3]},
		{name: "kind", kind: Decision, limit: -1, want: []Event{events[0], events[2], events[3]}},
		{name: "kind and ID", kind: Decision, id: first.ID, after: events[0].Sequence, want: events[3:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := store.EventsAfter(ctx, tc.kind, tc.id, tc.after, tc.limit)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("page = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
	for _, key := range []Key{{Kind: "unknown"}, {ID: first.ID}} {
		if _, err := store.EventsAfter(ctx, key.Kind, key.ID, 0, 0); !errors.Is(err, ErrInvalidEventFilter) {
			t.Errorf("filter %v: got %v, want ErrInvalidEventFilter", key, err)
		}
	}
}

// Rejects a repeat that appends a second event, and a step that blocks an
// event of another resource.
func TestRecordEventOnceAppendsOncePerStep(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "seter.db"))
	key, other := Key{Kind: Decision, ID: "a"}, Key{Kind: Decision, ID: "b"}
	writeChange(t, store, key, Change{Phase: "asked", Cause: "first"})
	writeChange(t, store, other, Change{Phase: "asked", Cause: "first"})
	once := func(k Key, step string) bool {
		t.Helper()
		appended, err := store.RecordEventOnce(t.Context(), k, step, "seen "+step)
		if err != nil {
			t.Fatal(err)
		}
		return appended
	}
	if !once(key, "x") || once(key, "x") || !once(key, "y") || !once(other, "x") {
		t.Fatal("RecordEventOnce did not append exactly once for each resource and step")
	}
	events, err := store.Events(t.Context(), key)
	if err != nil || len(events) != 3 {
		t.Fatalf("events = %+v, %v; want first, x and y", events, err)
	}
	if _, err := store.RecordEventOnce(t.Context(), Key{Kind: Decision, ID: "absent"}, "x", "seen"); err == nil {
		t.Fatal("an event was recorded for a resource that does not exist")
	}
	if _, err := store.RecordEventOnce(t.Context(), key, "", "seen"); err == nil {
		t.Fatal("an event without a step was recorded")
	}
}
