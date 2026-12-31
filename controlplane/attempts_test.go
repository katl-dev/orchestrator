package controlplane

import (
	"bytes"
	"encoding/hex"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/measures"
)

func grantAttempt(t *testing.T, store *Store, grant Grant) AttemptRecord {
	t.Helper()
	record, err := store.GrantAttempt(t.Context(), grant)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func attemptSnapshot(t *testing.T, store *Store, id string) Resource {
	t.Helper()
	resource, err := store.Get(t.Context(), Key{Kind: Attempt, ID: id})
	if err != nil {
		t.Fatal(err)
	}
	return resource
}

func assertAttemptSnapshot(t *testing.T, store *Store, id string, want Resource) {
	t.Helper()
	got := attemptSnapshot(t, store, id)
	if got.Revision != want.Revision || got.Phase != want.Phase || !bytes.Equal(got.Data, want.Data) {
		t.Fatalf("attempt snapshot = %+v, want unchanged %+v", got, want)
	}
}

func assertPushReport(t *testing.T, store *Store, push Push, wantOutcome PushOutcome, wantMove bool) {
	t.Helper()
	outcome, move, err := store.RecordPush(t.Context(), push)
	if err != nil || outcome != wantOutcome || move != wantMove {
		t.Fatalf("record push %d = (%q, %t, %v), want (%q, %t, nil)", push.Number, outcome, move, err, wantOutcome, wantMove)
	}
}

func assertCommitEnvironment(t *testing.T, store *Store, commit, want string) {
	t.Helper()
	identity, known, err := store.CommitEnvironment(t.Context(), commit)
	if err != nil || identity != want || known != (want != "") {
		t.Fatalf("environment for %s = (%q, %t, %v), want (%q, %t, nil)", commit, identity, known, err, want, want != "")
	}
}

func TestAttemptGenerationsSurviveReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orchestrator.db")
	store := openStore(t, path)
	ids := make(map[string]bool)
	for i, test := range []struct {
		item       string
		generation int64
	}{{"A", 1}, {"A", 2}, {"B", 1}, {"A", 3}, {"A", 4}} {
		if i == 4 {
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store = reopenStore(t, path, "o/r")
		}

		grant := Grant{
			ControlPlaneBuild: "unknown",
			RunnerBuild:       "unknown",
			WorkItem:          test.item,
			Role:              "implementer",
			TemplateDigest:    "template",
			Inputs:            LeaseInputs{RoleInputs{}},
			Profile:           "harness/model/effort",
			WritesBranch:      true,
			Branch:            "wi-a",
			Charged:           []int{7, 8},
			StartHead:         "head",
			Rates:             map[string]agent.Price{"model": {Input: 2}},
		}
		attempt := grantAttempt(t, store, grant)
		if _, err := hex.DecodeString(attempt.ID); err != nil || len(attempt.ID) != 32 || ids[attempt.ID] {
			t.Fatalf("invalid or repeated attempt ID %q", attempt.ID)
		}
		ids[attempt.ID] = true

		loaded, err := store.Attempt(t.Context(), attempt.ID)
		if err != nil || loaded.Generation != test.generation || loaded.State != measures.StateOpen ||
			loaded.Granted.IsZero() || !reflect.DeepEqual(loaded.Grant, grant) {
			t.Fatalf("attempt on %s = (%+v, %v), want open generation %d with grant %+v", test.item, loaded, err, test.generation, grant)
		}
	}
}

func TestExpiredAttemptSettlesFencedAndIgnoresRepeat(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	ctx := t.Context()
	id := grantAttempt(t, store, Grant{WorkItem: "A", Role: "implementer", WritesBranch: true, Branch: "wi-a"}).ID
	key := Key{Kind: Attempt, ID: id}
	pending := Push{AttemptID: id, Number: 1, Commit: "before-expiry", Kind: PushPassing}
	if changed, err := store.SettleApplied(ctx, id); err == nil || changed {
		t.Fatalf("settle open attempt = (%t, %v), want error", changed, err)
	}
	assertPushReport(t, store, pending, PushPending, true)
	if changed, err := store.ExpireAttempt(ctx, id); err != nil || !changed {
		t.Fatalf("expire attempt = (%t, %v), want change", changed, err)
	}
	expired, err := store.Attempt(ctx, id)
	if err != nil || expired.State != measures.StateExpired || expired.Ended.IsZero() {
		t.Fatalf("expired attempt = (%+v, %v), want expired with an end time", expired, err)
	}
	if changed, err := store.ExpireAttempt(ctx, id); err != nil || changed {
		t.Fatalf("expire expired attempt = (%t, %v), want no change", changed, err)
	}
	assertPushReport(t, store, pending, PushHeld, false)
	assertPushReport(t, store, Push{AttemptID: id, Number: 2, Commit: "late", Kind: PushPassing}, PushHeld, false)

	report := AttemptResult{
		Outcome:             measures.OutcomeDone,
		Need:                "need",
		Verdict:             "verdict",
		Usage:               map[string]agent.Tokens{"model": {Input: 12}},
		UsageSequence:       3,
		UsageFinal:          true,
		Compactions:         1,
		CompactionsObserved: true,
		Loads: map[agent.LoadKind]map[string]agent.Tokens{
			agent.LoadStart: {"model": {Input: 4}},
		},
		LoadsObserved: true,
		Body:          []byte(`{"result":"original"}`),
	}
	record, apply, err := store.EndAttempt(ctx, id, report)
	if err != nil || apply || record.State != measures.StateSettled || record.Settlement != measures.SettlementFenced {
		t.Fatalf("end expired attempt = (%+v, %t, %v), want fenced settlement", record, apply, err)
	}
	stored, err := store.Attempt(ctx, id)
	if err != nil || stored.Outcome != report.Outcome || stored.Need != report.Need ||
		stored.Verdict != report.Verdict || stored.UsageSequence != report.UsageSequence ||
		!reflect.DeepEqual(stored.Usage, report.Usage) || !bytes.Equal(stored.Result, report.Body) {
		t.Fatalf("stored result = (%+v, %v), want %+v", stored, err, report)
	}
	if !stored.Ended.Equal(expired.Ended) {
		t.Errorf("late result changed the end time from %v to %v", expired.Ended, stored.Ended)
	}
	if !stored.UsageFinal || stored.Compactions != report.Compactions || !stored.CompactionsObserved ||
		!reflect.DeepEqual(stored.Loads, report.Loads) || !stored.LoadsObserved {
		t.Errorf("stored usage facts = %+v, want %+v", stored, report)
	}

	settled := attemptSnapshot(t, store, id)
	if changed, err := store.ExpireAttempt(ctx, id); err != nil || changed {
		t.Fatalf("expire settled attempt = (%t, %v), want no change", changed, err)
	}
	if changed, err := store.SettleApplied(ctx, id); err != nil || changed {
		t.Fatalf("settle fenced attempt = (%t, %v), want no change", changed, err)
	}
	repeat := AttemptResult{
		Outcome:       measures.OutcomeFailed,
		Usage:         map[string]agent.Tokens{"model": {Input: 99}},
		UsageSequence: 4,
	}
	if got, apply, err := store.EndAttempt(ctx, id, repeat); err != nil || apply || !reflect.DeepEqual(got, stored) {
		t.Fatalf("end settled attempt = (%+v, %t, %v), want stored result with no application", got, apply, err)
	}
	assertAttemptSnapshot(t, store, id, settled)
	assertPhases(t, store, key, []phaseEvent{
		{"", "open", "granted"},
		{"open", "expired", "lease expired"},
		{"expired", "ended", "result"},
		{"ended", "settled", "fenced"},
	})
}

func TestAttemptFenceUsesLatestWriter(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	ctx := t.Context()
	grant := Grant{WorkItem: "A", Role: "implementer", WritesBranch: true, Branch: "wi-a"}
	earlier := grantAttempt(t, store, grant).ID
	current := grantAttempt(t, store, grant).ID
	reviewer := grantAttempt(t, store, Grant{WorkItem: "A", Role: "reviewer"}).ID

	assertPushReport(t, store, Push{AttemptID: earlier, Number: 1, Commit: "old", Kind: PushPassing}, PushHeld, false)
	report := AttemptResult{Outcome: measures.OutcomeDone, Usage: map[string]agent.Tokens{"model": {Output: 8}}, UsageSequence: 2}
	record, apply, err := store.EndAttempt(ctx, earlier, report)
	if err != nil || apply || record.State != measures.StateSettled || record.Settlement != measures.SettlementFenced {
		t.Fatalf("end superseded writer = (%+v, %t, %v), want fenced settlement", record, apply, err)
	}
	stored, err := store.Attempt(ctx, earlier)
	if err != nil || !reflect.DeepEqual(stored.Usage, report.Usage) || stored.UsageSequence != report.UsageSequence {
		t.Fatalf("superseded writer's stored usage = (%+v, %v), want %+v", stored, err, report)
	}

	assertPushReport(t, store, Push{AttemptID: current, Number: 1, Commit: "current", Kind: PushPassing}, PushPending, true)
	for _, id := range []string{current, reviewer} {
		record, apply, err := store.EndAttempt(ctx, id, report)
		if err != nil || !apply || record.State != measures.StateEnded {
			t.Fatalf("end current attempt = (%+v, %t, %v), want ended and apply", record, apply, err)
		}
		ended := attemptSnapshot(t, store, id)
		if changed, err := store.ExpireAttempt(ctx, id); err != nil || changed {
			t.Fatalf("expire ended attempt = (%t, %v), want no change", changed, err)
		}
		if got, apply, err := store.EndAttempt(ctx, id, AttemptResult{}); err != nil || !apply || !reflect.DeepEqual(got, record) {
			t.Fatalf("retry ended attempt = (%+v, %t, %v), want original result and apply", got, apply, err)
		}
		assertAttemptSnapshot(t, store, id, ended)

		if changed, err := store.SettleApplied(ctx, id); err != nil || !changed {
			t.Fatalf("settle ended attempt = (%t, %v), want change", changed, err)
		}
		settled, err := store.Attempt(ctx, id)
		if err != nil || settled.State != measures.StateSettled || settled.Settlement != measures.SettlementApplied {
			t.Fatalf("settled attempt = (%+v, %v), want applied settlement", settled, err)
		}
		assertPhases(t, store, Key{Kind: Attempt, ID: id}, []phaseEvent{
			{"", "open", "granted"},
			{"open", "ended", "result"},
			{"ended", "settled", "applied"},
		})
	}
}

func TestAttemptPushesKeepOriginalReportsInNumberOrder(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	ctx := t.Context()
	id := grantAttempt(t, store, Grant{WorkItem: "A", Role: "implementer", WritesBranch: true, Branch: "wi-a"}).ID
	first := Push{AttemptID: id, Number: 1, Commit: "one", Replaces: "start", Kind: PushPassing}
	second := Push{AttemptID: id, Number: 2, Commit: "two", Replaces: "one", Kind: PushPassing}
	third := Push{AttemptID: id, Number: 3, Commit: "three", Replaces: "one", Kind: PushPassing}
	fourth := Push{AttemptID: id, Number: 4, Commit: "four", Replaces: "three", Kind: PushPassing}

	assertPushReport(t, store, first, PushPending, true)
	assertPushReport(t, store, first, PushPending, true)
	if err := store.RecordPushOutcome(ctx, id, 1, PushMoved); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordPushOutcome(ctx, id, 1, PushCompareFailed); err != nil {
		t.Fatal(err)
	}
	assertPushReport(t, store, first, PushMoved, false)
	assertPushReport(t, store, third, PushPending, true)
	assertPushReport(t, store, second, PushHeld, false)

	conflict := third
	conflict.Commit = "different"
	assertPushReport(t, store, conflict, PushHeld, false)
	stopped, err := store.Attempt(ctx, id)
	if err != nil || stopped.Stop != "push number reused" || stopped.State != measures.StateOpen {
		t.Fatalf("attempt after push number reuse = (%+v, %v), want stopped open attempt", stopped, err)
	}

	assertPushReport(t, store, fourth, PushHeld, false)
	assertPushReport(t, store, third, PushHeld, false)
	pushes, err := store.Pushes(ctx, id)
	want := []PushRecord{
		{Push: first, Outcome: PushMoved},
		{Push: second, Outcome: PushHeld},
		{Push: third, Outcome: PushHeld},
		{Push: fourth, Outcome: PushHeld},
	}
	if err != nil || !slices.Equal(pushes, want) {
		t.Fatalf("push history = (%+v, %v), want %+v", pushes, err, want)
	}
	if record, apply, err := store.EndAttempt(ctx, id, AttemptResult{}); err != nil || apply ||
		record.State != measures.StateSettled || record.Settlement != measures.SettlementFenced {
		t.Fatalf("end stopped attempt = (%+v, %t, %v), want fenced settlement", record, apply, err)
	}
}

// A repeat or another push of the same commit must not overwrite its first
// identity. A reused number cannot add an identity for a different commit.
func TestPassingPushKeepsFirstCommitEnvironment(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	id := grantAttempt(t, store, Grant{WorkItem: "A", Role: "implementer", WritesBranch: true, Branch: "wi-a"}).ID
	push := Push{AttemptID: id, Number: 1, Commit: "checked", Kind: PushPassing, Environment: "first"}
	assertPushReport(t, store, push, PushPending, true)
	assertCommitEnvironment(t, store, push.Commit, "first")

	push.Environment = "different"
	assertPushReport(t, store, push, PushPending, true)
	assertCommitEnvironment(t, store, push.Commit, "first")

	push.Number++
	assertPushReport(t, store, push, PushPending, true)
	assertCommitEnvironment(t, store, push.Commit, "first")

	conflict := push
	conflict.Commit = "refused"
	assertPushReport(t, store, conflict, PushHeld, false)
	assertCommitEnvironment(t, store, conflict.Commit, "")
	assertCommitEnvironment(t, store, push.Commit, "first")
}

func TestCompareFailureStopsAttempt(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	ctx := t.Context()
	id := grantAttempt(t, store, Grant{WorkItem: "A", Role: "implementer", WritesBranch: true, Branch: "wi-a"}).ID

	// A salvage must be held even when the fence would admit a passing round.
	assertPushReport(t, store, Push{
		AttemptID:   id,
		Number:      1,
		Commit:      "salvage",
		Kind:        PushSalvage,
		Environment: "unverified",
	}, PushHeld, false)
	assertCommitEnvironment(t, store, "salvage", "")
	push := Push{AttemptID: id, Number: 2, Commit: "passing", Kind: PushPassing}
	assertPushReport(t, store, push, PushPending, true)
	if err := store.RecordPushOutcome(ctx, id, push.Number, PushCompareFailed); err != nil {
		t.Fatal(err)
	}

	stopped, err := store.Attempt(ctx, id)
	if err != nil || stopped.Stop != "compare failed" {
		t.Fatalf("attempt after failed compare = (%+v, %v), want stopped", stopped, err)
	}
	assertPushReport(t, store, push, PushCompareFailed, false)
	assertPushReport(t, store, Push{AttemptID: id, Number: 3, Commit: "later", Kind: PushPassing}, PushHeld, false)
}

func TestFenceAdmits(t *testing.T) {
	for _, test := range []struct {
		name  string
		facts fenceFacts
		want  bool
	}{
		{"current push", fenceFacts{measures.StateOpen, false, true, 3, 3, 2, 1}, true},
		{"expired push", fenceFacts{measures.StateExpired, false, true, 3, 3, 2, 1}, false},
		{"stopped push", fenceFacts{measures.StateOpen, true, true, 3, 3, 2, 1}, false},
		{"non-writing push", fenceFacts{measures.StateOpen, false, false, 3, 3, 2, 1}, false},
		{"superseded push", fenceFacts{measures.StateOpen, false, true, 3, 4, 2, 1}, false},
		{"push number too low", fenceFacts{measures.StateOpen, false, true, 3, 3, 2, 3}, false},
		{"push number equal", fenceFacts{measures.StateOpen, false, true, 3, 3, 2, 2}, false},
		{"current writer result", fenceFacts{measures.StateOpen, false, true, 3, 3, 0, 1}, true},
		{"superseded writer result", fenceFacts{measures.StateOpen, false, true, 3, 4, 0, 1}, false},
		{"current non-writer result", fenceFacts{measures.StateOpen, false, false, 3, 4, 0, 1}, true},
		{"stopped non-writer result", fenceFacts{measures.StateOpen, true, false, 3, 4, 0, 1}, false},
		{"expired non-writer result", fenceFacts{measures.StateExpired, false, false, 3, 4, 0, 1}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := fenceAdmits(test.facts); got != test.want {
				t.Fatalf("fenceAdmits(%+v) = %t, want %t", test.facts, got, test.want)
			}
		})
	}
}

func TestUnknownAttemptReportsWriteNothing(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	ctx := t.Context()
	key := Key{Kind: Attempt, ID: "missing"}
	push := Push{AttemptID: key.ID, Number: 1, Commit: "late", Kind: PushPassing}
	if _, move, err := store.RecordPush(ctx, push); !errors.Is(err, ErrUnknownAttempt) || move {
		t.Fatalf("record unknown push = move %t, error %v, want ErrUnknownAttempt", move, err)
	}
	if _, apply, err := store.EndAttempt(ctx, key.ID, AttemptResult{}); !errors.Is(err, ErrUnknownAttempt) || apply {
		t.Fatalf("end unknown attempt = apply %t, error %v, want ErrUnknownAttempt", apply, err)
	}

	if snapshot := attemptSnapshot(t, store, key.ID); snapshot.Revision != 0 {
		t.Fatalf("unknown attempt has snapshot %+v", snapshot)
	}
	if pushes, err := store.Pushes(ctx, key.ID); err != nil || len(pushes) != 0 {
		t.Fatalf("pushes for unknown attempt = (%+v, %v), want empty", pushes, err)
	}
	assertPhases(t, store, key, nil)
}

func TestGenericWriteRejectsAttempt(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	ctx := t.Context()
	id := grantAttempt(t, store, Grant{WorkItem: "A", Role: "implementer"}).ID
	before := attemptSnapshot(t, store, id)
	key := Key{Kind: Attempt, ID: id}
	if changed, err := store.Write(ctx, key, Change{ExpectedRevision: before.Revision, Phase: "settled", Cause: "generic write"}); err == nil || changed {
		t.Fatalf("generic attempt write = (%t, %v), want error", changed, err)
	}
	assertAttemptSnapshot(t, store, id, before)
}

// Records stored while attempts carried a lane still load; the lane is ignored.
func TestAttemptStoredWithLaneLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orchestrator.db")
	store := openStore(t, path)
	ctx := t.Context()
	want := grantAttempt(t, store, Grant{
		WorkItem: "A",
		Role:     "implementer",
		Profile:  "harness/model/effort",
		Charged:  []int{7},
	})
	if _, err := store.db.ExecContext(ctx, "UPDATE attempts SET data = json_set(data, '$.lane', 'b')"); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := store.db.QueryRowContext(ctx, "SELECT data FROM attempts WHERE id = ?", want.ID).Scan(&stored); err != nil ||
		!strings.Contains(stored, `"lane":"b"`) {
		t.Fatalf("stored row = (%q, %v), want a lane field", stored, err)
	}

	loaded, err := store.Attempt(ctx, want.ID)
	if err != nil || !reflect.DeepEqual(loaded, want) {
		t.Fatalf("attempt = (%+v, %v), want %+v", loaded, err, want)
	}
	all, err := store.Attempts(ctx)
	if err != nil || len(all) != 1 || !reflect.DeepEqual(all[0], want) {
		t.Fatalf("attempts = (%+v, %v), want [%+v]", all, err, want)
	}
}

func TestMechanicalGrantRejectsReviewedHead(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	for _, grant := range []Grant{
		{WorkItem: "1", Role: RebaseRole, StartHead: "head", Inputs: LeaseInputs{RebaseInputs{Onto: "onto"}}, Branch: "wi-1", WritesBranch: true, ReviewedHead: "reviewed"},
		{WorkItem: "1", StartHead: "head", Inputs: LeaseInputs{&GateRun{}}, ReviewedHead: "reviewed"},
	} {
		if _, err := store.GrantAttempt(t.Context(), grant); err == nil {
			t.Errorf("accepted mechanical grant with a reviewed head: %+v", grant)
		}
	}
}

func TestBranchWriterGrantNamesItsBranch(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "orchestrator.db"))
	if _, err := store.GrantAttempt(t.Context(), Grant{WorkItem: "A", Role: "implementer", WritesBranch: true}); err == nil {
		t.Fatal("granted a branch writer that names no branch")
	}
	id := grantAttempt(t, store, Grant{WorkItem: "A", Role: "implementer", WritesBranch: true, Branch: "wi-a"}).ID
	assertPushReport(t, store, Push{AttemptID: id, Number: 1, Commit: "one", Kind: PushPassing}, PushPending, true)
	if err := store.RecordPushOutcome(t.Context(), id, 1, PushPending); err == nil {
		t.Fatal("recorded pending as a push outcome")
	}
	if err := store.RecordPushOutcome(t.Context(), id, 1, PushHeld); err != nil {
		t.Fatal(err)
	}
	// Holding a push is not a failed compare and leaves the attempt running.
	if record, err := store.Attempt(t.Context(), id); err != nil || record.Stop != "" {
		t.Fatalf("attempt after a held push = (%+v, %v), want it not stopped", record, err)
	}
}
