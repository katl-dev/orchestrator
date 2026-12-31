package runner

import (
	"encoding/json"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/runnerclient"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

const developmentBuild = `
IFS= read -r input || :
output=${input#*'"output":"'}
output=${output%%'"'*}
cp local-edit "$output/image"
printf '%s\n' '{"artifacts":["image"]}'
`

func developmentFixture(t *testing.T, runtime, requestTime time.Duration, build string) (requestFixture, string) {
	t.Helper()
	cleanLog := filepath.Join(t.TempDir(), "clean")
	f := newRequestFixture(t, runtime, requestTime, func(r *Runner, lease *apiv1.Lease) {
		env, err := exec.LookPath("env")
		if err != nil {
			t.Fatal(err)
		}
		r.cfg.Sandbox.Env = env
		r.currentUser = func() (*user.User, error) { return &user.User{Username: "runner"}, nil }
		r.layout.runtimeRoot = t.TempDir()
		r.cfg.Slots["vm"] = 1
		lease.JourneyBuild = requestShell(build)
		lease.JourneyUp = &apiv1.Command{Args: testWorldArgv(worldUpScript, worldOutput(t, []string{}, target.Position{
			Name:  "operator",
			Kind:  target.KindUser,
			Exec:  []string{"echo"},
			Tools: []string{"ping"},
		}, target.Position{
			Name:  "setup",
			Kind:  target.KindSetup,
			Exec:  []string{"echo"},
			Tools: []string{"shell"},
		}))}
		lease.JourneyClean = &apiv1.Command{Args: testWorldArgv(worldCleanScript, cleanLog)}
		lease.JourneyTimeoutMillis = 10_000
	})
	writeTestFile(t, filepath.Join(f.worktree, "local-edit"), "uncommitted edit\n")
	return f, cleanLog
}

func expectDevelopmentCall(t *testing.T, f requestFixture, status int, args ...string) string {
	t.Helper()
	number, reply := callWorld(t, f.socket, "", args...)
	if reply.Status != status {
		t.Fatalf("world %v = %d, want %d: %s", args, reply.Status, status, reply.Output)
	}
	dir := f.r.layout.worldReportsDir(f.lease.WorkItem, f.lease.AttemptId)
	record := readWorldCall(t, dir, number)
	if record.Purpose != target.PurposeDevelop || record.End == nil {
		t.Fatalf("world %v record = %+v", args, record)
	}
	return string(reply.Output)
}

func TestDevelopmentDeadline(t *testing.T) {
	// Reject reply budgets that omit cleanup or allow less time than cleanup needs.
	const journeyMillis = 1_250
	f := newRequestFixture(t, 0, 10*time.Second, func(_ *Runner, lease *apiv1.Lease) {
		lease.JourneyTimeoutMillis = journeyMillis
	})
	cleanup := developmentCleanupTimeout(f.lease)
	got := f.r.developmentDeadline(f.lease.GetAttemptId())
	if got <= cleanup {
		t.Errorf("development deadline = %s, want more than the cleanup budget %s", got, cleanup)
	}
	if want := millis(journeyMillis) + cleanup; got != want {
		t.Errorf("development deadline = %s, want %s", got, want)
	}
	if got := f.r.developmentDeadline("unknown"); got != 0 {
		t.Errorf("development deadline for unknown attempt = %s, want 0", got)
	}
}

func TestDevelopmentWorldLifecycle(t *testing.T) {
	// Reject a committed-only build, evidence-producing up, and deletion of
	// live artifacts by a subsequent build. The turn's end must also clean up.
	f, cleanLog := developmentFixture(t, 0, 10*time.Second, developmentBuild)
	r, id := f.r, developmentID(f.lease.AttemptId)
	if out := expectDevelopmentCall(t, f, 0, "open", "--setup", "a setup"); !strings.Contains(out, "setup (setup): shell") {
		t.Fatal(out)
	}
	var input target.UpInput
	if err := json.Unmarshal([]byte(readTestFile(t, filepath.Join(r.layout.worldDir(id), "home/input"))), &input); err != nil {
		t.Fatal(err)
	}
	if input.Purpose != target.PurposeDevelop || input.Source != f.worktree || input.Setup.Nodes != 1 || input.Setup.Config != "a setup" || len(input.Artifacts) != 1 {
		t.Fatalf("up input = %+v", input)
	}
	assertWorldText(t, input.Artifacts[0], "uncommitted edit\n")
	expectDevelopmentCall(t, f, 2, "open")
	expectDevelopmentCall(t, f, 0, "setup", "shell", "hello")
	f.call(t, 0, "build")
	for {
		if out := f.call(t, 0, "wait", "2"); !strings.Contains(out, "still running") {
			break
		}
	}
	assertWorldText(t, input.Artifacts[0], "uncommitted edit\n")
	kinds, err := worldCallKinds(r.layout.worldReportsDir(f.lease.WorkItem, f.lease.AttemptId))
	if err != nil || len(kinds) != 0 {
		t.Fatalf("development calls reached journey evidence: %v, %v", kinds, err)
	}
	results, err := r.pendingCommandResults(f.lease.AttemptId)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range results {
		if result.GetName() == worldUp || result.GetName() == buildOperation {
			t.Fatalf("development operation recorded as evidence: %+v", result)
		}
	}
	expectDevelopmentCall(t, f, 0, "close")
	assertWorldGone(t, r, id)
	expectDevelopmentCall(t, f, 0, "open")
	f.finish(t)
	assertWorldGone(t, r, id)
	if got := readTestFile(t, cleanLog); got != "{\"live\":[]}\n{\"live\":[]}\n" {
		t.Fatalf("clean inputs = %q", got)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.fits(map[string]int32{"vm": 1}) {
		t.Fatal("turn end did not release vm")
	}
}

func TestDevelopmentWorldRefusesClaimedSlots(t *testing.T) {
	// Reject an open that steals capacity from a waiting lease or kept world.
	f, _ := developmentFixture(t, 0, 10*time.Second, developmentBuild)
	r := f.r
	r.mu.Lock()
	lease := testLease("waiting", f.lease.StartHead)
	lease.Slots["vm"] = 1
	r.enqueue(&attempt{lease: lease, phase: waiting})
	r.mu.Unlock()
	expectDevelopmentCall(t, f, 2, "open")
	r.mu.Lock()
	r.waiting = nil
	r.worldVM["kept"] = worldSlots{vm: 1}
	r.mu.Unlock()
	expectDevelopmentCall(t, f, 2, "open")
	r.mu.Lock()
	delete(r.worldVM, "kept")
	r.mu.Unlock()
	expectDevelopmentCall(t, f, 2, "open", "--nodes", "2")
	expectDevelopmentCall(t, f, 2, "open", "--nodes", "0")
	expectDevelopmentCall(t, f, 2, "open", "--nodes", "1", "--nodes", "1")
	expectDevelopmentCall(t, f, 2, "close", "")
	if got := f.units.startCount(checkPrefix + f.lease.AttemptId); got != 0 {
		t.Fatalf("refused opens started %d builds", got)
	}
	f.finish(t)
}

func TestDevelopmentWorldRefusesSlotsHeldByPreparingJourney(t *testing.T) {
	// Reject both granting the preparing journey's VM slot to a development
	// world and counting its preparation reservation and world record twice.
	f, cleanLog := developmentFixture(t, 0, 10*time.Second, developmentBuild)
	r := f.r
	r.mu.Lock()
	r.cfg.Slots["build"] = 2
	r.cfg.Slots["vm"] = 2
	r.mu.Unlock()

	lease := testLease("journey", f.lease.GetStartHead())
	lease.WorkItem = "2"
	lease.Role = "journey-runner"
	lease.Slots["vm"] = 1
	lease.JourneySetup = &apiv1.JourneySetup{Nodes: 1}
	lease.JourneyTimeoutMillis = 10_000
	lease.JourneyBuild = &apiv1.Command{Args: testWorldArgv(`printf '{"artifacts":[]}'`)}
	unblock := filepath.Join(t.TempDir(), "unblock")
	lease.JourneyUp = &apiv1.Command{Args: testWorldArgv(`
while [[ ! -e "$1" ]]; do sleep .01; done
exit 7
`, unblock)}
	lease.JourneyClean = &apiv1.Command{Args: testWorldArgv(worldCleanScript, cleanLog)}
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitUntil(t, "journey up to start", func() bool {
		return f.units.startCount(vmPrefix+lease.GetAttemptId()) == 1
	})
	free := requestOnce(t, r).GetFreeSlots()
	if free["vm"] != 1 || free["build"] != 1 {
		t.Fatalf("free slots while journey boots = %v, want one vm and one build", free)
	}
	if got := expectDevelopmentCall(t, f, 2, "open", "--nodes", "2"); !strings.Contains(got, "no build or vm slots are free") {
		t.Fatalf("development world refusal = %q, want slot diagnostic", got)
	}
	writeTestFile(t, unblock, "")
	f.finish(t)
}

func TestDevelopmentWorldRefusesDuringRequest(t *testing.T) {
	// The active request must take precedence even when capacity is tight.
	f, _ := developmentFixture(t, 0, 10*time.Second, developmentBuild)
	r := f.r
	func() {
		r.mu.Lock()
		a := r.attempts[f.lease.AttemptId]
		a.activeRequest = &requestRun{number: 3}
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			a.activeRequest = nil
			r.mu.Unlock()
		}()

		for _, args := range [][]string{{"open"}, {"open", "--nodes", "2"}} {
			if out := expectDevelopmentCall(t, f, 2, args...); !strings.Contains(out, "request 3") || strings.Contains(out, "slots") {
				t.Fatalf("world %v refusal = %q, want request 3", args, out)
			}
		}
	}()
	if got := f.units.startCount(checkPrefix + f.lease.AttemptId); got != 0 {
		t.Fatalf("refused opens started %d builds", got)
	}
	f.finish(t)
}

func TestDevelopmentWorldOpeningAndClock(t *testing.T) {
	// Reject concurrent opens and a runtime limit that runs during the build.
	f, _ := developmentFixture(t, 900*time.Millisecond, 4*time.Second, "sleep 1.2\n"+developmentBuild)
	_, reader, _ := sendWorldRequest(t, f.socket, "", "open")
	waitUntil(t, "development build started", func() bool {
		return f.units.startCount(checkPrefix+f.lease.AttemptId) == 1
	})
	expectDevelopmentCall(t, f, 2, "open")
	time.Sleep(time.Second)
	state, err := f.units.state(t.Context(), unitPrefix+f.lease.AttemptId)
	if err != nil || !state.Active {
		t.Fatalf("turn stopped during build: %+v, %v", state, err)
	}
	var reply runnerclient.WorldReply
	if err := json.NewDecoder(reader).Decode(&reply); err != nil || reply.Status != 0 {
		t.Fatalf("open reply: %+v, %v", reply, err)
	}
	f.finish(t)
}

func TestDevelopmentWorldRequestBudget(t *testing.T) {
	// Reject an open that continues past the request budget.
	f, _ := developmentFixture(t, 0, 800*time.Millisecond, "exec sleep 30")
	if out := expectDevelopmentCall(t, f, 1, "open"); !strings.Contains(out, "request runtime spent") {
		t.Fatal(out)
	}
	expectDevelopmentCall(t, f, 2, "open")
	f.finish(t)
	assertWorldGone(t, f.r, developmentID(f.lease.AttemptId))
}

func TestDevelopmentWorldReconcile(t *testing.T) {
	// Reject retaining a world after its original turn disappeared.
	f, cleanLog := developmentFixture(t, 0, 10*time.Second, developmentBuild)
	expectDevelopmentCall(t, f, 0, "open")
	id := developmentID(f.lease.AttemptId)
	f.r.mu.Lock()
	f.r.attempts[f.lease.AttemptId].clock = nil
	f.r.mu.Unlock()
	f.r.reconcileWorlds(t.Context())
	assertWorldGone(t, f.r, id)
	assertWorldText(t, cleanLog, "{\"live\":[]}\n")
	f.finish(t)
}

func TestDevelopmentWorldStopsWithAttemptUnit(t *testing.T) {
	f, cleanLog := developmentFixture(t, 0, 10*time.Second, developmentBuild)
	expectDevelopmentCall(t, f, 0, "open")
	if err := f.units.stop(t.Context(), unitPrefix+f.lease.AttemptId); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, f.r)
	assertWorldGone(t, f.r, developmentID(f.lease.AttemptId))
	assertWorldText(t, cleanLog, "{\"live\":[]}\n")
}

func TestDevelopmentWorldCloseCancelsOpening(t *testing.T) {
	// Reject a close that waits for a slow build to finish naturally.
	f, _ := developmentFixture(t, 0, 10*time.Second, "exec sleep 30")
	_, reader, _ := sendWorldRequest(t, f.socket, "", "open")
	waitUntil(t, "development build started", func() bool {
		return f.units.startCount(checkPrefix+f.lease.AttemptId) == 1
	})
	expectDevelopmentCall(t, f, 0, "close")
	var reply runnerclient.WorldReply
	if err := json.NewDecoder(reader).Decode(&reply); err != nil || reply.Status != 1 {
		t.Fatalf("cancelled open = %+v, %v", reply, err)
	}
	f.finish(t)
	f.r.mu.Lock()
	defer f.r.mu.Unlock()
	if !f.r.fits(map[string]int32{"build": 1, "vm": 1}) {
		t.Fatal("cancelled open retained slots")
	}
}

func TestDevelopmentWorldReservationSurvivesRestartUntilClean(t *testing.T) {
	// Reject dropping VM reservations at restart or restoring a development
	// world as a live world for the adopted attempt.
	r, _ := worldFixture(t, newProcessUnits(t))
	r.cfg.Slots = map[string]int{"build": 1, "vm": 2}
	dir := t.TempDir()
	cleanLog, allowClean := filepath.Join(dir, "clean"), filepath.Join(dir, "allow-clean")
	lease := worldLease(t, r, "owner", cleanLog)
	lease.JourneyClean.Args = testWorldArgv("[[ -f \"$2\" ]]\n"+worldCleanScript, cleanLog, allowClean)
	id := developmentID(lease.AttemptId)
	r.attempts[lease.AttemptId].clock = newTurnClock(roles.Limits{})
	r.developVM[id] = &developmentWorld{attempt: lease.AttemptId, vm: 2}
	if _, err := r.startWorld(t.Context(), lease, target.UpInput{
		ID:      id,
		Purpose: target.PurposeDevelop,
		Setup:   target.UpSetup{Nodes: 2},
		Source:  r.layout.worktree(lease.WorkItem),
	}); err != nil {
		t.Fatal(err)
	}
	closeWorldRunner(t, r)
	r = reopenWorldRunner(t, r)
	r.reconcileWorlds(t.Context())
	if r.fits(map[string]int32{"vm": 1}) {
		t.Fatal("failed cleanup freed the restored world reservation")
	}
	writeTestFile(t, allowClean, "")
	r.reconcileWorlds(t.Context())
	assertWorldGone(t, r, id)
	assertWorldText(t, cleanLog, "{\"live\":[]}\n")
	if !r.fits(map[string]int32{"vm": 2}) {
		t.Fatal("successful cleanup did not free the restored world reservation")
	}
}
