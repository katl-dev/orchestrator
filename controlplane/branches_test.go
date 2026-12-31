package controlplane

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/measures"
)

// fakeBranches is a fake GitHub branch: heads maps a branch to its commit.
type fakeBranches struct {
	heads    map[string]string
	reads    int
	updates  [][3]string // branch, before, after
	readErr  error
	onRead   func() // Runs at the first read, as another writer would.
	updateFn func(branch, before, after string) error
}

func (f *fakeBranches) BranchHead(_ context.Context, branch string) (string, error) {
	f.reads++
	if hook := f.onRead; hook != nil {
		f.onRead = nil
		hook()
	}
	return f.heads[branch], f.readErr
}

func (f *fakeBranches) UpdateBranch(_ context.Context, branch, before, after string) error {
	f.updates = append(f.updates, [3]string{branch, before, after})
	return f.updateFn(branch, before, after)
}

// movesCleanly applies the update as GitHub does when the compare holds.
func (f *fakeBranches) movesCleanly(branch, before, after string) error {
	want := before
	if before == zeroOID {
		want = ""
	}
	if f.heads[branch] != want {
		return errors.New("Something went wrong while executing your query")
	}
	f.heads[branch] = after
	return nil
}

func newTestMover(leases *Leases, refs *fakeBranches) *workItemMover {
	return &workItemMover{
		store:      leases.store,
		refs:       refs,
		now:        time.Now,
		failed:     make(map[pushKey]pushRetry),
		delay:      func(int) time.Duration { return time.Millisecond },
		beforeMove: noopBeforeMove,
	}
}

func noopBeforeMove(context.Context, string, string) error { return nil }

type pushFixture struct {
	leases *Leases
	refs   *fakeBranches
	mover  *workItemMover
	id     string
	item   string
}

func newPushFixture(t *testing.T) pushFixture {
	t.Helper()
	leases, _ := testLeases(t)
	refs := &fakeBranches{heads: map[string]string{"wi-A": "start"}}
	refs.updateFn = refs.movesCleanly
	record, err := leases.store.GrantAttempt(t.Context(), Grant{
		Runner:       "a",
		Grace:        time.Hour,
		WorkItem:     "A",
		Role:         "implementer",
		WritesBranch: true,
		Branch:       "wi-A",
		StartHead:    "start",
	})
	if err != nil {
		t.Fatal(err)
	}
	return pushFixture{leases: leases, refs: refs, mover: newTestMover(leases, refs), id: record.ID, item: "A"}
}

func (f pushFixture) report(t *testing.T, number int64, commit, replaces string, kind PushKind) SyncAnswer {
	t.Helper()
	return syncRunner(t, f.leases, "a", SyncReport{Pushes: []PushReport{{
		Generation: 1,
		Push:       Push{AttemptID: f.id, Number: number, Commit: commit, Replaces: replaces, Kind: kind},
	}}})
}

func (f pushFixture) reconcile(t *testing.T) time.Duration {
	t.Helper()
	after, err := f.mover.reconcile(t.Context(), Key{Kind: WorkItem, ID: f.item})
	if err != nil {
		t.Fatal(err)
	}
	return after
}

func wantAcks(t *testing.T, answer SyncAnswer, want ...PushAck) {
	t.Helper()
	if !slices.Equal(answer.PushAcks, want) {
		t.Fatalf("push acknowledgements = %+v, want %+v", answer.PushAcks, want)
	}
}

func TestPassingPushMovesBranchOnce(t *testing.T) {
	f := newPushFixture(t)
	// The report is recorded before anything moves, and a sync moves nothing.
	wantAcks(t, f.report(t, 1, "one", "start", PushPassing))
	if len(f.refs.updates) != 0 || f.refs.reads != 0 {
		t.Fatalf("sync called GitHub: %d reads, %d updates", f.refs.reads, len(f.refs.updates))
	}
	if pushes, err := f.leases.store.Pushes(t.Context(), f.id); err != nil || len(pushes) != 1 || pushes[0].Outcome != PushPending {
		t.Fatalf("recorded pushes = (%+v, %v), want one pending", pushes, err)
	}

	f.reconcile(t)
	if f.refs.heads["wi-A"] != "one" || len(f.refs.updates) != 1 || f.refs.updates[0] != [3]string{"wi-A", "start", "one"} {
		t.Fatalf("branch = %q after updates %v, want one move from start to one", f.refs.heads["wi-A"], f.refs.updates)
	}
	wantAcks(t, f.report(t, 1, "one", "start", PushPassing), PushAck{AttemptID: f.id, Number: 1, Moved: true})

	// Repeats of the report and of the pass move nothing twice.
	f.reconcile(t)
	wantAcks(t, f.report(t, 1, "one", "start", PushPassing), PushAck{AttemptID: f.id, Number: 1, Moved: true})
	if len(f.refs.updates) != 1 {
		t.Fatalf("repeats made %d updates, want 1", len(f.refs.updates))
	}

	// The next round replaces the commit the branch was moved to.
	f.report(t, 2, "two", "one", PushPassing)
	f.reconcile(t)
	if f.refs.heads["wi-A"] != "two" || len(f.refs.updates) != 2 {
		t.Fatalf("branch = %q after %d updates, want two", f.refs.heads["wi-A"], len(f.refs.updates))
	}
}

// Reject calling the hook after the update, passing the current branch head,
// or settling a pending push when its preparation fails.
func TestBranchMoveWaitsForPreparation(t *testing.T) {
	f := newPushFixture(t)
	f.report(t, 1, "one", "start", PushPassing)
	var calls int
	f.mover.beforeMove = func(_ context.Context, branch, commit string) error {
		calls++
		if branch != "wi-A" || commit != "one" || len(f.refs.updates) != 0 {
			t.Fatalf("hook for %s at %s after %v", branch, commit, f.refs.updates)
		}
		if calls == 1 {
			return errors.New("preparation failed")
		}
		return nil
	}
	if wait := f.reconcile(t); wait <= 0 {
		t.Fatal("failed preparation did not request a retry")
	}
	pushes, err := f.leases.store.Pushes(t.Context(), f.id)
	if err != nil || len(pushes) != 1 || pushes[0].Outcome != PushPending || len(f.refs.updates) != 0 {
		t.Fatalf("pushes = (%+v, %v), updates = %v after failed preparation", pushes, err, f.refs.updates)
	}
	f.mover.now = func() time.Time { return time.Now().Add(time.Second) }
	f.reconcile(t)
	if calls != 2 || len(f.refs.updates) != 1 || f.refs.heads["wi-A"] != "one" {
		t.Fatalf("hook calls = %d, updates = %v, head = %q after retry", calls, f.refs.updates, f.refs.heads["wi-A"])
	}
}

// Reject preparing an inadmissible push or moving one after preparation
// closes the lease fence.
func TestBranchMoveFencesPreparation(t *testing.T) {
	for _, test := range []struct {
		name     string
		wantHook bool
		outcome  PushOutcome
	}{
		{"closed fence", false, PushHeld},
		{"failed compare", false, PushCompareFailed},
		{"fence closes during preparation", true, PushHeld},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newPushFixture(t)
			f.report(t, 1, "one", "start", PushPassing)
			expire := func() {
				if _, err := f.leases.store.ExpireAttempt(t.Context(), f.id); err != nil {
					t.Fatal(err)
				}
			}
			switch test.name {
			case "closed fence":
				expire()
			case "failed compare":
				f.refs.heads["wi-A"] = "unexpected"
			}
			called := false
			f.mover.beforeMove = func(context.Context, string, string) error {
				called = true
				if test.wantHook {
					expire()
				}
				return nil
			}
			f.reconcile(t)
			pushes, err := f.leases.store.Pushes(t.Context(), f.id)
			if err != nil || len(pushes) != 1 || pushes[0].Outcome != test.outcome ||
				called != test.wantHook || len(f.refs.updates) != 0 {
				t.Fatalf("pushes = (%+v, %v), hook called = %t, updates = %v", pushes, err, called, f.refs.updates)
			}
		})
	}
}

func TestBranchCreatedWhenReplacedHeadIsZeros(t *testing.T) {
	f := newPushFixture(t)
	delete(f.refs.heads, "wi-A")
	f.report(t, 1, "one", "0000000000000000000000000000000000000000", PushPassing)
	f.reconcile(t)
	if f.refs.heads["wi-A"] != "one" || f.refs.updates[0][1] != zeroOID {
		t.Fatalf("branch = %q after updates %v, want it created with an all-zeros expectation", f.refs.heads["wi-A"], f.refs.updates)
	}
}

func TestLostUpdateResponseFollowsTheBranchRead(t *testing.T) {
	f := newPushFixture(t)
	// The update lands and the response is lost: only the read says so.
	f.refs.updateFn = func(branch, before, after string) error {
		_ = f.refs.movesCleanly(branch, before, after)
		return errors.New("response lost")
	}
	f.report(t, 1, "one", "start", PushPassing)
	f.reconcile(t)
	wantAcks(t, f.report(t, 1, "one", "start", PushPassing), PushAck{AttemptID: f.id, Number: 1, Moved: true})
	if len(f.refs.updates) != 1 {
		t.Fatalf("a landed move was repeated: %v", f.refs.updates)
	}
}

func TestFailedUpdateRetriesWhileBranchIsAtExpectedHead(t *testing.T) {
	f := newPushFixture(t)
	failing := true
	f.refs.updateFn = func(branch, before, after string) error {
		if failing {
			return errors.New("transient")
		}
		return f.refs.movesCleanly(branch, before, after)
	}
	f.report(t, 1, "one", "start", PushPassing)
	if after := f.reconcile(t); after <= 0 {
		t.Fatalf("pending push asks for a pass after %v, want a backoff", after)
	}
	wantAcks(t, f.report(t, 1, "one", "start", PushPassing))

	failing = false
	time.Sleep(5 * time.Millisecond) // The retry waits out its backoff.
	f.reconcile(t)
	if len(f.refs.updates) != 2 || f.refs.updates[0] != f.refs.updates[1] {
		t.Fatalf("updates = %v, want the same move twice", f.refs.updates)
	}
	wantAcks(t, f.report(t, 1, "one", "start", PushPassing), PushAck{AttemptID: f.id, Number: 1, Moved: true})
}

func TestBackoffIsNotShortenedByUnrelatedWakeups(t *testing.T) {
	f := newPushFixture(t)
	f.mover.delay = func(int) time.Duration { return time.Hour }
	f.refs.updateFn = func(string, string, string) error { return errors.New("transient") }
	f.report(t, 1, "one", "start", PushPassing)
	f.reconcile(t)
	reads := f.refs.reads
	if after := f.reconcile(t); after <= 0 || f.refs.reads != reads {
		t.Fatalf("early wakeup = after %v and %d extra reads, want it to wait out the backoff", after, f.refs.reads-reads)
	}
}

func TestBranchReadFailureLeavesPushPending(t *testing.T) {
	f := newPushFixture(t)
	f.refs.readErr = errors.New("read failed")
	f.report(t, 1, "one", "start", PushPassing)
	if after := f.reconcile(t); after <= 0 {
		t.Fatalf("failed read asks for a pass after %v, want a backoff", after)
	}
	if len(f.refs.updates) != 0 {
		t.Fatalf("moved the branch without reading it: %v", f.refs.updates)
	}
	if pushes, _ := f.leases.store.Pushes(t.Context(), f.id); pushes[0].Outcome != PushPending {
		t.Fatalf("push outcome = %q, want pending", pushes[0].Outcome)
	}
}

func TestForeignHeadFailsCompareAndStopsAttempt(t *testing.T) {
	f := newPushFixture(t)
	f.refs.heads["wi-A"] = "maintainer"
	f.report(t, 1, "one", "start", PushPassing)
	f.reconcile(t)
	if len(f.refs.updates) != 0 {
		t.Fatalf("moved a branch that held another head: %v", f.refs.updates)
	}
	answer := f.report(t, 1, "one", "start", PushPassing)
	wantAcks(t, answer, PushAck{AttemptID: f.id, Number: 1})
	if !slices.Contains(answer.Stop, f.id) {
		t.Fatalf("stop = %v, want the attempt", answer.Stop)
	}
	record, err := f.leases.store.Attempt(t.Context(), f.id)
	if err != nil || record.Stop != "compare failed" {
		t.Fatalf("attempt = (%+v, %v), want stopped on a failed compare", record, err)
	}
	// A branch absent when a head was expected fails the compare the same way.
	g := newPushFixture(t)
	delete(g.refs.heads, "wi-A")
	g.report(t, 1, "one", "start", PushPassing)
	g.reconcile(t)
	if pushes, _ := g.leases.store.Pushes(t.Context(), g.id); pushes[0].Outcome != PushCompareFailed || len(g.refs.updates) != 0 {
		t.Fatalf("absent branch: outcome %q after updates %v, want a failed compare", pushes[0].Outcome, g.refs.updates)
	}
}

func TestPushOfAnAttemptNoLongerOpenIsSalvage(t *testing.T) {
	f := newPushFixture(t)
	// Reported while open, then the lease expires before the branch moves.
	f.report(t, 1, "one", "start", PushPassing)
	if _, err := f.leases.store.ExpireAttempt(t.Context(), f.id); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	if f.refs.reads != 0 || len(f.refs.updates) != 0 {
		t.Fatalf("expired attempt made %d reads and %d updates, want no GitHub call", f.refs.reads, len(f.refs.updates))
	}
	wantAcks(t, f.report(t, 1, "one", "start", PushPassing), PushAck{AttemptID: f.id, Number: 1})

	// A push that arrives after expiry is held at once, and so is a salvage.
	wantAcks(t, f.report(t, 2, "two", "one", PushPassing), PushAck{AttemptID: f.id, Number: 2})
	wantAcks(t, f.report(t, 3, "three", "one", PushSalvage), PushAck{AttemptID: f.id, Number: 3})
	f.reconcile(t)
	if f.refs.reads != 0 || len(f.refs.updates) != 0 || f.refs.heads["wi-A"] != "start" {
		t.Fatalf("branch = %q, reads %d, updates %v, want it untouched", f.refs.heads["wi-A"], f.refs.reads, f.refs.updates)
	}
	pushes, err := f.leases.store.Pushes(t.Context(), f.id)
	if err != nil || len(pushes) != 3 {
		t.Fatalf("pushes = (%+v, %v), want the three recorded", pushes, err)
	}
	for _, push := range pushes {
		if push.Outcome != PushHeld {
			t.Errorf("push %d outcome = %q, want held", push.Number, push.Outcome)
		}
	}
}

func TestPushReportedAfterTheDeadlineExpiresTheLease(t *testing.T) {
	leases, offset := testLeases(t)
	record, err := leases.store.GrantAttempt(t.Context(), Grant{
		Runner:       "a",
		Grace:        time.Minute,
		WorkItem:     "A",
		Role:         "implementer",
		WritesBranch: true,
		Branch:       "wi-A",
	})
	if err != nil {
		t.Fatal(err)
	}
	*offset = time.Hour // The controller has not yet processed the deadline.
	answer := syncRunner(t, leases, "a", SyncReport{Pushes: []PushReport{{
		Generation: 1,
		Push:       Push{AttemptID: record.ID, Number: 1, Commit: "late", Kind: PushPassing, Environment: "checked-shell"},
	}}})
	wantAcks(t, answer, PushAck{AttemptID: record.ID, Number: 1})
	assertCommitEnvironment(t, leases.store, "late", "checked-shell")
	if got, _ := leases.store.Attempt(t.Context(), record.ID); got.State != measures.StateExpired {
		t.Fatalf("attempt state = %q, want expired", got.State)
	}
}

func TestResultWaitsForTheRoundPushedWithIt(t *testing.T) {
	f := newPushFixture(t)
	result := AttemptReport{ID: f.id, Generation: 1, Result: &AttemptResult{Outcome: measures.OutcomeDone}}
	answer := syncRunner(t, f.leases, "a", SyncReport{
		Pushes:   []PushReport{{Generation: 1, Push: Push{AttemptID: f.id, Number: 1, Commit: "one", Replaces: "start", Kind: PushPassing}}},
		Attempts: []AttemptReport{result},
	})
	// The round is recorded and has no outcome yet, so the result is not
	// taken: the attempt stays open and its lease is renewed.
	wantAcks(t, answer)
	if len(answer.Renewed) != 1 || len(answer.Acknowledged) != 0 {
		t.Fatalf("answer = %+v, want the lease renewed and the result left pending", answer)
	}
	if err := f.leases.RecordResult(t.Context(), "a", f.id, 1, *result.Result); !errors.Is(err, ErrResultPushPending) {
		t.Fatalf("upload of the result while the move is pending = %v, want it held for retry", err)
	}
	if got, _ := f.leases.store.Attempt(t.Context(), f.id); got.State != measures.StateOpen {
		t.Fatalf("attempt state = %q, want open until the round has an outcome", got.State)
	}
	f.reconcile(t)
	if f.refs.heads["wi-A"] != "one" {
		t.Fatalf("branch = %q, want the final round moved", f.refs.heads["wi-A"])
	}

	// The runner repeats the result and the push report; both now settle.
	answer = syncRunner(t, f.leases, "a", SyncReport{
		Pushes:   []PushReport{{Generation: 1, Push: Push{AttemptID: f.id, Number: 1, Commit: "one", Replaces: "start", Kind: PushPassing}}},
		Attempts: []AttemptReport{result},
	})
	wantAcks(t, answer, PushAck{AttemptID: f.id, Number: 1, Moved: true})
	if got, _ := f.leases.store.Attempt(t.Context(), f.id); got.State != measures.StateEnded {
		t.Fatalf("attempt state = %q, want the result taken once the round has an outcome", got.State)
	}
}

func TestTransitionDuringTheBranchReadStopsTheMove(t *testing.T) {
	for name, transition := range map[string]func(*testing.T, pushFixture){
		"lease expires": func(t *testing.T, f pushFixture) {
			if _, err := f.leases.store.ExpireAttempt(t.Context(), f.id); err != nil {
				t.Fatal(err)
			}
		},
		"newer push is recorded": func(t *testing.T, f pushFixture) {
			f.report(t, 2, "two", "one", PushPassing)
		},
		"replacement is granted": func(t *testing.T, f pushFixture) {
			if _, err := f.leases.store.GrantAttempt(t.Context(), Grant{
				Runner:       "b",
				Grace:        time.Hour,
				WorkItem:     "A",
				Role:         "implementer",
				WritesBranch: true,
				Branch:       "wi-A",
			}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPushFixture(t)
			f.report(t, 1, "one", "start", PushPassing)
			// The fence closes while the mover's first read of the branch is outstanding.
			f.refs.onRead = func() { transition(t, f) }
			f.reconcile(t)
			if len(f.refs.updates) != 0 || f.refs.heads["wi-A"] != "start" {
				t.Fatalf("updates = %v, branch = %q: a stale push moved the branch", f.refs.updates, f.refs.heads["wi-A"])
			}
			pushes, _ := f.leases.store.Pushes(t.Context(), f.id)
			if pushes[0].Outcome != PushHeld {
				t.Fatalf("push outcome = %q, want held and not a failed compare", pushes[0].Outcome)
			}
			if record, _ := f.leases.store.Attempt(t.Context(), f.id); record.Stop == "compare failed" {
				t.Fatal("a fenced push stopped its attempt as a failed compare")
			}
		})
	}
}

func TestStopSurvivesARunnerThatLostTheAcknowledgement(t *testing.T) {
	f := newPushFixture(t)
	f.refs.heads["wi-A"] = "maintainer"
	f.report(t, 1, "one", "start", PushPassing)
	f.reconcile(t)
	if answer := f.report(t, 1, "one", "start", PushPassing); !slices.Contains(answer.Stop, f.id) {
		t.Fatalf("stop = %v, want the attempt", answer.Stop)
	}
	// The runner restarted before it acted on the stop, and its acknowledged
	// push is no longer reported. Its next heartbeat still hears the stop.
	answer := syncRunner(t, f.leases, "a", SyncReport{Attempts: []AttemptReport{{ID: f.id, Generation: 1}}})
	if !slices.Contains(answer.Stop, f.id) {
		t.Fatalf("heartbeat stop = %v, want the stopped attempt", answer.Stop)
	}
}

func TestGrantWithoutABranchHoldsItsPushWithoutContactingGitHub(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	store := openStore(t, path)
	id := grantAttempt(t, store, Grant{
		Runner:       "a",
		Grace:        time.Hour,
		WorkItem:     "A",
		Role:         "implementer",
		WritesBranch: true,
		Branch:       "wi-A",
		StartHead:    "start",
	}).ID
	// A grant stored before attempts named their branch has no such field.
	if _, err := store.db.Exec(`UPDATE attempts SET data = json_remove(data, '$.branch') WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = reopenStore(t, path, "o/r")
	leases := NewLeases(store, LeaseConfig{})
	refs := &fakeBranches{heads: map[string]string{"": "start"}}
	refs.updateFn = refs.movesCleanly
	mover := newTestMover(leases, refs)
	syncRunner(t, leases, "a", SyncReport{Pushes: []PushReport{{
		Generation: 1,
		Push:       Push{AttemptID: id, Number: 1, Commit: "one", Replaces: "start", Kind: PushPassing},
	}}})
	if _, err := mover.reconcile(t.Context(), Key{Kind: WorkItem, ID: "A"}); err != nil {
		t.Fatal(err)
	}
	if refs.reads != 0 || len(refs.updates) != 0 {
		t.Fatalf("%d reads and %d updates for a push with no branch to move", refs.reads, len(refs.updates))
	}
	pushes, err := store.Pushes(t.Context(), id)
	if err != nil || len(pushes) != 1 || pushes[0].Outcome != PushHeld || pushes[0].Commit != "one" {
		t.Fatalf("pushes = (%+v, %v), want the commit recorded and held", pushes, err)
	}
}

func TestUnknownAndForeignAttemptPushesAreAcknowledgedAndRecordNothing(t *testing.T) {
	f := newPushFixture(t)
	for name, report := range map[string]PushReport{
		"unknown attempt":  {Generation: 1, Push: Push{AttemptID: "nope", Number: 1, Commit: "unknown", Kind: PushPassing, Environment: "shell"}},
		"other generation": {Generation: 9, Push: Push{AttemptID: f.id, Number: 1, Commit: "wrong-generation", Kind: PushPassing, Environment: "shell"}},
	} {
		answer := syncRunner(t, f.leases, "a", SyncReport{Pushes: []PushReport{report}})
		wantAcks(t, answer, PushAck{AttemptID: report.AttemptID, Number: 1})
		if !slices.Contains(answer.Stop, report.AttemptID) {
			t.Errorf("%s: stop = %v, want the attempt", name, answer.Stop)
		}
		assertCommitEnvironment(t, f.leases.store, report.Commit, "")
	}
	answer := syncRunner(t, f.leases, "b", SyncReport{Pushes: []PushReport{{
		Generation: 1,
		Push:       Push{AttemptID: f.id, Number: 1, Commit: "foreign", Kind: PushPassing, Environment: "shell"},
	}}})
	wantAcks(t, answer, PushAck{AttemptID: f.id, Number: 1})
	assertCommitEnvironment(t, f.leases.store, "foreign", "")
	if pushes, _ := f.leases.store.Pushes(t.Context(), f.id); len(pushes) != 0 {
		t.Fatalf("recorded %+v for reports the attempt does not own", pushes)
	}
}

func TestResyncFindsItemsWithPendingPushesBeforeTheyHaveAResource(t *testing.T) {
	f := newPushFixture(t)
	f.report(t, 1, "one", "start", PushPassing)
	keys, err := f.leases.store.resyncKeys(t.Context(), WorkItem)
	if err != nil || !slices.Equal(keys, []Key{{Kind: WorkItem, ID: "A"}}) {
		t.Fatalf("resync keys = (%v, %v), want the item with a pending push", keys, err)
	}
	f.reconcile(t)
	if keys, _ := f.leases.store.resyncKeys(t.Context(), WorkItem); len(keys) != 0 {
		t.Fatalf("resync keys after the move = %v, want none", keys)
	}
}

func TestWorkItemControllerMovesBranchOnRecord(t *testing.T) {
	f := newPushFixture(t)
	controller, err := NewController(f.leases.store, WorkItem, time.Minute, NewBranchStep(f.leases.store, f.refs, noopBeforeMove))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		controller.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	f.report(t, 1, "one", "start", PushPassing)
	deadline := time.Now().Add(10 * time.Second)
	for {
		pushes, _ := f.leases.store.Pushes(t.Context(), f.id)
		if len(pushes) == 1 && pushes[0].Outcome == PushMoved {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("recorded pushes = %+v, want the push moved by the controller", pushes)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPushBackoffIsCappedAndJittered(t *testing.T) {
	for retries := range 40 {
		for range 20 {
			if got := pushBackoff(retries); got <= 0 || got > pushBackoffMax {
				t.Fatalf("backoff after %d retries = %v, want within (0, %v]", retries, got, pushBackoffMax)
			}
		}
	}
	seen := make(map[time.Duration]bool)
	for range 20 {
		seen[pushBackoff(30)] = true
	}
	if len(seen) < 2 {
		t.Fatal("backoff at the cap is not jittered")
	}
}
