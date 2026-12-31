package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/target"
)

const worldDocument = `{"positions":[{"name":"operator","kind":"user","exec":["tool"],"tools":["ping"]}],"docs":[]}`

const worldUpScript = `
IFS= read -r input || [[ -n "$input" ]]
printf '%s\n' "$input" >"$HOME/input"
printf '%s\n' "$PWD" "$HOME" "$TEST_CACHE" "$SHELL_VAR" >&2
printf '%s\n' "$1"
`

const worldCleanScript = `
IFS= read -r input || [[ -n "$input" ]]
printf '%s\n' "$input" >>"$1"
`

func worldFixture(t *testing.T, u units) (*Runner, repoFixture) {
	t.Helper()
	env, err := exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(t.TempDir(), "ca")
	writeTestFile(t, ca, "")
	r, err := New(Config{
		Root:        servicesRoot(t),
		RuntimeRoot: t.TempDir(),
		Sandbox:     sandbox.Tools{Env: env, CABundle: ca},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeRunnerState(r) })
	r.units, r.poll = u, 10*time.Millisecond
	if _, fake := u.(*processUnits); fake {
		r.currentUser = func() (*user.User, error) { return &user.User{Username: "runner"}, nil }
	}
	r.nix = newFakeNix(t).run
	r.checkNix(t.Context())
	repo := testRepo(t)
	if err := r.layout.ensureMirror(t.Context(), repo.remote); err != nil {
		t.Fatal(err)
	}
	return r, repo
}

func worldLease(t *testing.T, r *Runner, id, cleanLog string) *apiv1.Lease {
	t.Helper()
	lease := testLease(id, "")
	lease.JourneyUp = &apiv1.Command{Args: testWorldArgv(worldUpScript, worldDocument)}
	lease.JourneyClean = &apiv1.Command{Args: testWorldArgv(worldCleanScript, cleanLog)}
	lease.JourneyTimeoutMillis = 5_000
	a := &attempt{lease: lease, phase: waiting}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.saveAttempt(a); err != nil {
		t.Fatal(err)
	}
	r.attempts[id] = a
	return lease
}

func testWorldArgv(script string, args ...string) []string {
	return append([]string{"bash", "--noprofile", "--norc", "-ec", script, "world"}, args...)
}

func testWorldInput(id string) target.UpInput {
	return target.UpInput{ID: id, Purpose: target.PurposeJourney}
}

func startTestWorld(t *testing.T, r *Runner, lease *apiv1.Lease, id string) target.UpOutput {
	t.Helper()
	out, err := r.startWorld(t.Context(), lease, testWorldInput(id))
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Positions) != 1 || out.Positions[0].Name != "operator" || len(out.Docs) != 0 {
		t.Fatalf("world output = %+v, want operator position and no docs", out)
	}
	return out
}

func assertWorldGone(t *testing.T, r *Runner, id string) {
	t.Helper()
	if _, err := r.loadWorld(t.Context(), id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("world %s record still present: %v", id, err)
	}
	assertRemovalAbsent(t, r.layout.worldDir(id))
	names, err := r.worldUnitNames(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if worldUnitID(name) == id {
			t.Fatalf("world %s still has unit or runtime directory %s", id, name)
		}
	}
	var uses int
	if err := r.db.QueryRow("SELECT COUNT(*) FROM environment_uses WHERE work_item = ?", "vm/"+id).Scan(&uses); err != nil || uses != 0 {
		t.Fatalf("world %s environment uses = %d, %v", id, uses, err)
	}
}

func assertWorldText(t *testing.T, path, want string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || string(data) != want {
		t.Fatalf("file %s = %q, %v, want %q", path, data, err, want)
	}
}

func assertFreeVMSlots(t *testing.T, r *Runner, want int32) {
	t.Helper()
	if got := requestOnce(t, r).GetFreeSlots()["vm"]; got != want {
		t.Fatalf("reported free vm slots = %d, want %d", got, want)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.fits(map[string]int32{"vm": want}) || r.fits(map[string]int32{"vm": want + 1}) {
		t.Fatalf("admission does not match %d free vm slots", want)
	}
}

func acknowledgeWorldAttempt(t *testing.T, r *Runner, id string) {
	t.Helper()
	if err := r.receive(t.Context(), &apiv1.SyncResponse{Acknowledged: []string{id}}); err != nil {
		t.Fatal(err)
	}
}

func closeWorldRunner(t *testing.T, r *Runner) {
	t.Helper()
	if err := r.db.Close(); err != nil {
		t.Fatal(err)
	}
	if r.runtimeLock != nil {
		if err := r.runtimeLock.Close(); err != nil {
			t.Fatal(err)
		}
		r.runtimeLock = nil
	}
}

func closeRunnerState(r *Runner) {
	_ = r.db.Close()
	if r.runtimeLock != nil {
		_ = r.runtimeLock.Close()
		r.runtimeLock = nil
	}
}

func reopenWorldRunner(t *testing.T, r *Runner) *Runner {
	t.Helper()
	restarted, err := New(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeRunnerState(restarted) })
	restarted.units, restarted.nix, restarted.poll, restarted.currentUser = r.units, r.nix, r.poll, r.currentUser
	restarted.checkNix(t.Context())
	if err := restarted.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	return restarted
}

func TestWorldLifecycle(t *testing.T) {
	// Reject stopping a successful up or sweeping units whose names share
	// the released world's prefix.
	u := newProcessUnits(t)
	r, _ := worldFixture(t, u)
	cleanLog := filepath.Join(t.TempDir(), "clean")
	lease := worldLease(t, r, "owner", cleanLog)
	lease.JourneyUp.Args = testWorldArgv(`
sleep 60 &
printf '%s\n' "$!" >"$HOME/pid"
`+worldUpScript, worldDocument)
	lease.JourneyClean.Args = testWorldArgv(`
IFS= read -r pid <"$HOME/pid"
kill -0 "$pid"
`+worldCleanScript, cleanLog)
	id, sibling := "wi-1-j1", "wi-1-j10"
	startTestWorld(t, r, lease, id)
	startTestWorld(t, r, lease, sibling)

	up := u.spec(vmPrefix + id)
	state, err := u.state(t.Context(), up.Name)
	if err != nil || !state.Active || !state.Exited || !up.Remain || up.Slice != vmSlice {
		t.Fatalf("up unit = %+v, state = %+v, %v", up, state, err)
	}
	dir := r.layout.worldDir(id)
	home := filepath.Join(dir, "home")
	assertWorldText(t, up.Stderr, strings.Join([]string{
		r.layout.trustedMain(),
		home,
		filepath.Join(dir, "cache"),
		"from the shell",
		"",
	}, "\n"))
	data, err := os.ReadFile(filepath.Join(home, "input"))
	if err != nil {
		t.Fatal(err)
	}
	var input target.UpInput
	if err := json.Unmarshal(data, &input); err != nil || input.ID != id || input.StateDir != dir {
		t.Fatalf("up input = %+v, %v", input, err)
	}
	if results, err := r.pendingCommandResults(lease.AttemptId); err != nil || len(results) != 2 || !results[0].GetHost() {
		t.Fatalf("recorded up results = %v, %v", results, err)
	}
	_, call, err := r.runWorldCommand(t.Context(), id, lease.AttemptId, "read-input", testWorldArgv(`cat "$HOME/input"`),
		nil, filepath.Join(dir, "units"), time.Second, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(call.Stdout); err != nil || string(got) != string(data) {
		t.Fatalf("later unit read %q, %v, want up input %q", got, err, data)
	}
	if err := r.releaseWorld(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	assertWorldText(t, cleanLog, "{\"live\":[\"wi-1-j10\"]}\n")
	clean := u.spec(vmPrefix + id + ".clean")
	if clean.Slice != vmSlice || clean.Dir != r.layout.trustedMain() || !slices.Contains(clean.Argv, "HOME="+home) {
		t.Fatalf("clean unit = %+v", clean)
	}
	assertWorldGone(t, r, id)
	if _, err := os.Stat(r.layout.worldDir(sibling)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.loadWorld(t.Context(), sibling); err != nil {
		t.Fatal(err)
	}
	if state, err := u.state(t.Context(), vmPrefix+sibling); err != nil || !state.Active {
		t.Fatalf("sibling state = %+v, %v", state, err)
	}
}

func TestWorldUpFailuresTearDown(t *testing.T) {
	// Reject treating any active unit as ready, or keeping resources when
	// up fails, runs out of time or returns an invalid allowlist.
	for _, tc := range []struct {
		name, script, want string
	}{
		{"invalid output", "printf 'invalid\n'; printf 'up-log\n' >&2", "journeys.up output"},
		{"failed command", "printf 'up-log\n' >&2; exit 3", "failed with status 3"},
		{"timeout", "printf 'up-log\n' >&2; sleep 60", "timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := worldFixture(t, newProcessUnits(t))
			cleanLog := filepath.Join(t.TempDir(), "clean")
			lease := worldLease(t, r, "owner", cleanLog)
			lease.JourneyUp.Args = testWorldArgv(tc.script)
			if tc.name == "timeout" {
				lease.JourneyTimeoutMillis = 500
			}
			_, err := r.startWorld(t.Context(), lease, testWorldInput("wi-1-j1"))
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "up-log") {
				t.Fatalf("up error = %v, want %q and stderr", err, tc.want)
			}
			assertWorldText(t, cleanLog, "{\"live\":[]}\n")
			assertWorldGone(t, r, "wi-1-j1")
		})
	}
}

func TestWorldCleanExcludesNewStarts(t *testing.T) {
	// Computing the live list before taking the gate lets clean race a new up.
	u := newProcessUnits(t)
	r, _ := worldFixture(t, u)
	dir := t.TempDir()
	log, unblock := filepath.Join(dir, "clean"), filepath.Join(dir, "unblock")
	lease := worldLease(t, r, "owner", log)
	lease.JourneyClean.Args = testWorldArgv(worldCleanScript+`
while [[ ! -e "$2" ]]; do sleep .01; done
`, log, unblock)
	startTestWorld(t, r, lease, "first")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	released := make(chan error, 1)
	go func() { released <- r.releaseWorld(ctx, "first") }()
	waitUntil(t, "clean to receive its live list", func() bool {
		data, _ := os.ReadFile(log)
		return string(data) == "{\"live\":[]}\n"
	})

	blocked, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	_, err := r.startWorld(blocked, lease, testWorldInput("second"))
	if !errors.Is(err, context.DeadlineExceeded) || u.startCount(vmPrefix+"second") != 0 {
		t.Fatalf("up during clean = %v, starts = %d", err, u.startCount(vmPrefix+"second"))
	}
	writeTestFile(t, unblock, "")
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	startTestWorld(t, r, lease, "second")
	order := u.startOrder()
	if want := []string{vmPrefix + "first", vmPrefix + "first.clean", vmPrefix + "second"}; !slices.Equal(order, want) {
		t.Fatalf("units started in order %v, want %v", order, want)
	}
}

func TestWorldUpPinsTrustedMainWithoutBlockingFetch(t *testing.T) {
	// Reject moving the checkout during up or blocking other preparations
	// until up ends.
	r, repo := worldFixture(t, newProcessUnits(t))
	dir := t.TempDir()
	ready, unblock := filepath.Join(dir, "up-ready"), filepath.Join(dir, "up-unblock")
	lease := worldLease(t, r, "owner", filepath.Join(dir, "clean"))
	lease.JourneyUp.Args = testWorldArgv(`
: >"$2"
while [[ ! -e "$3" ]]; do sleep .01; done
printf '%s\n' "$1"
`, worldDocument, ready, unblock)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.startWorld(ctx, lease, testWorldInput("world"))
		done <- err
	}()
	waitUntil(t, "up to block", func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})
	newHead := repo.commit(t, "main", map[string]string{"change": "new head"})
	fetch, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if err := r.layout.ensureMirror(fetch, repo.remote); err != nil {
		t.Fatal(err)
	}
	trustedHead := func() string {
		return strings.TrimSpace(fixtureGit(t, r.layout.trustedMain(), "rev-parse", "HEAD"))
	}
	if got := trustedHead(); got != repo.main {
		t.Fatalf("trusted HEAD during up = %s, want %s", got, repo.main)
	}
	writeTestFile(t, unblock, "")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := r.layout.ensureMirror(ctx, repo.remote); err != nil {
		t.Fatal(err)
	}
	if got := trustedHead(); got != newHead {
		t.Fatalf("trusted HEAD after up = %s, want %s", got, newHead)
	}
}

func TestWorldReconcileAfterRestart(t *testing.T) {
	// A restart keeps live base units and their runtime directories. It
	// stops interrupted calls, cleans lost owners and honours prior releases.
	u := newProcessUnits(t)
	r, _ := worldFixture(t, u)
	dir := t.TempDir()
	log, allowClean := filepath.Join(dir, "clean"), filepath.Join(dir, "allow-clean")
	held := worldLease(t, r, "held", log)
	lost := worldLease(t, r, "lost", log)
	startTestWorld(t, r, held, "alive")
	startTestWorld(t, r, lost, "gone")
	startTestWorld(t, r, held, "interrupted")
	if _, err := r.db.Exec("UPDATE worlds SET up_output = NULL WHERE id = 'interrupted'"); err != nil {
		t.Fatal(err)
	}
	held.JourneyClean.Args = testWorldArgv(worldCleanScript+`
if [[ ! -f "$2" ]]; then exit 1; fi
`, log, allowClean)
	const released = "dead-released"
	startTestWorld(t, r, held, released)
	if err := r.releaseWorld(t.Context(), released); err == nil {
		t.Fatal("clean succeeded before the fixture allowed it")
	}
	if _, err := r.loadWorld(t.Context(), released); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.layout.worldDir(released)); err != nil {
		t.Fatal(err)
	}
	if err := r.forgetAttempt("lost"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{vmPrefix + "alive.call", vmPrefix + "orphan"} {
		spec := u.spec(vmPrefix + "alive")
		spec.Name, spec.Argv = name, testWorldArgv("sleep 60")
		spec.Stdout, spec.Stderr = filepath.Join(dir, name+".out"), filepath.Join(dir, name+".err")
		if err := u.start(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(r.layout.hostRuntime(name), "leaf"), "runtime")
	}
	writeTestFile(t, filepath.Join(r.layout.hostRuntime(vmPrefix+"runtime-only"), "leaf"), "runtime")
	writeTestFile(t, filepath.Join(r.layout.worldDir("orphan"), "leaf"), "orphan")
	writeTestFile(t, filepath.Join(r.layout.worldDir("dir-only"), "leaf"), "orphan")

	// Reopen a database with world records from before holds were supported.
	if _, err := r.db.Exec("DROP TABLE kept_worlds"); err != nil {
		t.Fatal(err)
	}
	closeWorldRunner(t, r)
	restarted := reopenWorldRunner(t, r)
	assertRemovalAbsent(t, restarted.layout.hostRuntime(vmPrefix+"alive.call"))
	if names, err := u.list(t.Context(), vmPrefix+"alive."); err != nil || len(names) != 0 {
		t.Fatalf("interrupted calls survived adoption: %v, %v", names, err)
	}
	alive, err := restarted.loadWorld(t.Context(), "alive")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := alive.allowlist(); err != nil || len(out.Positions) != 1 || out.Positions[0].Name != "operator" {
		t.Fatalf("recovered allowlist = %+v, %v", out, err)
	}
	if _, err := os.Stat(restarted.layout.hostRuntime(vmPrefix + "alive")); err != nil {
		t.Fatal(err)
	}

	restarted.reconcileDisk(t.Context())
	for _, id := range []string{"gone", "interrupted", "orphan", "dir-only", "runtime-only"} {
		assertWorldGone(t, restarted, id)
	}
	if _, err := restarted.loadWorld(t.Context(), released); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, allowClean, "")
	restarted.reconcileDisk(t.Context())
	assertWorldGone(t, restarted, released)
	if state, err := u.state(t.Context(), vmPrefix+"alive"); err != nil || !state.Active {
		t.Fatalf("live world after reconcile = %+v, %v", state, err)
	}
	if got := restarted.diskOrphans[worldOwner]; got != 2 {
		t.Fatalf("orphan world directories = %d, want 2", got)
	}
	assertWorldText(t, log, "{\"live\":[\"alive\",\"gone\",\"interrupted\"]}\n"+
		strings.Repeat("{\"live\":[\"alive\"]}\n", 4))
	before := u.startOrder()
	restarted.reconcileDisk(t.Context())
	if after := u.startOrder(); !slices.Equal(before, after) {
		t.Fatalf("repeated reconcile started units: before %v, after %v", before, after)
	}
}

func TestWorldReconcileLeavesPendingOrphanToDrain(t *testing.T) {
	r, _ := worldFixture(t, newProcessUnits(t))
	ctx := t.Context()
	world := r.layout.worldDir("orphan")
	writeTestFile(t, filepath.Join(world, "leaf"), "orphan")
	table := fmt.Sprintf("1 0 0:1 / %s rw\n", world)
	r.layout.mountinfo = func() (string, error) { return table, nil }
	r.reconcileDisk(ctx)
	if !r.layout.removalPending(world) {
		t.Fatal("mounted orphan left no retry")
	}
	if got := r.diskOrphans[worldOwner]; got != 1 {
		t.Fatalf("orphan world directories = %d, want 1", got)
	}
	for range 2 {
		r.reconcileDisk(ctx)
	}
	if got := r.diskOrphans[worldOwner]; got != 1 {
		t.Fatalf("orphan world directories after repeated reconcile = %d, want 1", got)
	}
	table = ""
	makeRemovalDue(&r.layout, world)
	r.layout.drain(ctx)
	assertRemovalAbsent(t, world)
}

func TestKeptWorldSurvivesAcknowledgementAndRestart(t *testing.T) {
	// Reject liveness tied to the starter, a zero-length default hold, and
	// slot accounting that counts both owners or drops the world's reservation.
	u := newProcessUnits(t)
	r, _ := worldFixture(t, u)
	r.cfg.Slots = map[string]int{"build": 1, "vm": 3}
	dir := t.TempDir()
	cleanLog, allowClean := filepath.Join(dir, "clean"), filepath.Join(dir, "allow-clean")
	lease := worldLease(t, r, "starter", cleanLog)
	lease.JourneyClean.Args = testWorldArgv(`
[[ -f "$2" ]]
`+worldCleanScript, cleanLog, allowClean)
	lease.Slots["vm"] = 2
	const id = "kept"
	startTestWorld(t, r, lease, id)
	a := r.attempts[lease.AttemptId]
	r.reserve(a, 1)
	before := time.Now()
	if err := r.keepWorld(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	w, err := r.loadWorld(t.Context(), id)
	if err != nil || w.deadline.Before(before.Add(2*time.Hour-time.Millisecond)) ||
		w.deadline.After(time.Now().Add(2*time.Hour)) {
		t.Fatalf("default deadline = %v, %v, want two hours from now", w.deadline, err)
	}
	lease.WorldHoldMillis = 1
	if err := r.keepWorld(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if again, err := r.loadWorld(t.Context(), id); err != nil || !again.deadline.Equal(w.deadline) {
		t.Fatalf("repeat changed deadline to %v, %v", again.deadline, err)
	}
	assertFreeVMSlots(t, r, 1)
	r.reserve(a, -1)
	assertFreeVMSlots(t, r, 1)
	acknowledgeWorldAttempt(t, r, lease.AttemptId)
	assertFreeVMSlots(t, r, 1)
	closeWorldRunner(t, r)
	r = reopenWorldRunner(t, r)
	assertFreeVMSlots(t, r, 1)
	r.reconcileWorlds(t.Context())
	startTestWorld(t, r, worldLease(t, r, "other", cleanLog), "other")
	if err := r.releaseWorld(t.Context(), "other"); err != nil {
		t.Fatal(err)
	}
	assertWorldText(t, cleanLog, "{\"live\":[\"kept\"]}\n")
	if state, err := u.state(t.Context(), vmPrefix+id); err != nil || !state.Active {
		t.Fatalf("kept unit = %+v, %v", state, err)
	}
	if err := r.releaseWorld(t.Context(), id); err == nil {
		t.Fatal("clean succeeded before the fixture allowed it")
	}
	assertFreeVMSlots(t, r, 1)
	closeWorldRunner(t, r)
	r = reopenWorldRunner(t, r)
	assertFreeVMSlots(t, r, 1)
	writeTestFile(t, allowClean, "")
	r.reconcileWorlds(t.Context())
	assertWorldGone(t, r, id)
	assertFreeVMSlots(t, r, 3)
}

func TestKeptWorldExpires(t *testing.T) {
	// Reject a deadline that ignores the lease, disappears on restart or
	// allows calls and liveness to continue while the judge is still held.
	for _, mode := range []string{"unbound", "offline", "bound"} {
		t.Run(mode, func(t *testing.T) {
			r, _ := worldFixture(t, newProcessUnits(t))
			cleanLog := filepath.Join(t.TempDir(), "clean")
			lease := worldLease(t, r, "starter", cleanLog)
			vectorWorld(t, r, lease, "expiring", "expiring", []string{})
			hold := 250 * time.Millisecond
			if mode == "bound" {
				hold = time.Hour
			}
			lease.WorldHoldMillis = hold.Milliseconds()
			before := time.Now()
			if err := r.keepWorld(t.Context(), "expiring"); err != nil {
				t.Fatal(err)
			}
			w, err := r.loadWorld(t.Context(), "expiring")
			if err != nil || w.deadline.Before(before.Add(hold-time.Millisecond)) || w.deadline.After(time.Now().Add(hold)) {
				t.Fatalf("deadline = %v, %v, want %v from now", w.deadline, err, hold)
			}
			if mode == "bound" {
				judge := worldLease(t, r, "judge", cleanLog)
				if err := r.handWorld(t.Context(), w.id, judge.AttemptId); err != nil {
					t.Fatal(err)
				}
				// Expire the stored deadline after handoff so slow setup cannot reach it first.
				if _, err := r.db.Exec("UPDATE kept_worlds SET deadline_millis = 0 WHERE world_id = ?", "expiring"); err != nil {
					t.Fatal(err)
				}
			} else {
				acknowledgeWorldAttempt(t, r, lease.AttemptId)
			}
			if mode == "offline" {
				closeWorldRunner(t, r)
			}
			if mode != "bound" {
				time.Sleep(time.Until(w.deadline))
			}
			if mode == "offline" {
				r = reopenWorldRunner(t, r)
			}
			if mode == "bound" {
				judge := r.attempts["judge"].lease
				_, reply := callWorld(t, worldSocket(t, r, judge), "", "operator", "ping")
				if reply.Status != 2 || !strings.Contains(string(reply.Output), "world expiring is gone: its hold passed") {
					t.Fatalf("expired world reply = %+v", reply)
				}
			}
			if err := r.handWorld(t.Context(), w.id, "judge"); !errors.Is(err, errWorldHoldPassed) {
				t.Fatalf("expired handoff = %v, want hold passed", err)
			}
			r.reconcileWorlds(t.Context())
			assertWorldGone(t, r, w.id)
			assertWorldText(t, cleanLog, "{\"live\":[]}\n")
		})
	}
}
