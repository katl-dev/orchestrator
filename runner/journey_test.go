package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/target"
)

func TestJourneyAttempt(t *testing.T) {
	// Reject lazy world creation, accepting non-user or absent citations,
	// rejecting valid results because of an empty call reservation, and
	// disposing of a failed world before the judge can inspect it. Also reject
	// freeing an unkept world's slots before cleanup, or making it block its
	// own attempt when preparation resumes after restart.
	binary := buildHarnessExecutable(t)
	pass := func(call string) string {
		return fmt.Sprintf(`{"outcomes":[{"expected":"Ready","status":"pass","calls":[%q],"observed":"Ready."}],"surprises":[],"failed_state":null}`, call)
	}
	const unreached = `{"outcomes":[{"expected":"Ready","status":"unreached","calls":["1"],"observed":"No user command."}],"surprises":[{"call":null,"expected":"Ready","observed":"No user command.","severity":"blocking","explains":["1"],"repeated":"no","reproduced":null}],"failed_state":"Read call 1."}`
	const surprise = `{"outcomes":[{"expected":"Ready","status":"pass","calls":["3"],"observed":"Ready."}],"surprises":[{"call":"3","expected":"Ready","observed":"A warning.","severity":"nonblocking","explains":[],"repeated":"no","reproduced":null}],"failed_state":"Read call 1."}`
	for _, tc := range []struct {
		name, body, outcome            string
		keep, buildFail, upFail, empty bool
		cleanRetry                     bool
		restartWhileWaiting            bool
	}{
		{name: "pass", body: pass("3"), outcome: "done"},
		{name: "passing journey with failed cleanup", body: pass("3"), outcome: "done", cleanRetry: true},
		{name: "restart with ready world", body: pass("3"), outcome: "done", restartWhileWaiting: true},
		{name: "setup citation", body: pass("1"), outcome: "failed"},
		{name: "world citation", body: pass("2"), outcome: "failed"},
		{name: "absent citation", body: pass("9"), outcome: "failed"},
		{name: "unreached", body: unreached, outcome: "done", keep: true},
		{name: "surprise", body: surprise, outcome: "done", keep: true},
		{name: "empty record with surprise", body: surprise, outcome: "done", keep: true, empty: true},
		{name: "empty record with pass", body: pass("3"), outcome: "done", empty: true},
		{name: "build failure", body: pass("3"), outcome: "failed", buildFail: true},
		{name: "up failure", body: pass("3"), outcome: "failed", upFail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate, release := gateDecode(t, fake.New(binary, resultScript(t, tc.body)))
			cfg := runnerConfig(t, &uploadClient{}, "token", gate)
			cfg.Root = servicesRoot(t)
			cfg.RuntimeRoot = t.TempDir()
			cfg.Slots["vm"] = 2
			var err error
			cfg.Sandbox.Env, err = exec.LookPath("env")
			if err != nil {
				t.Fatal(err)
			}
			repo := testRepo(t)
			head := repo.commit(t, "feature", map[string]string{"content": "journey head\n"})
			cfg.Remote = repo.remote
			r := testRunner(t, cfg)
			r.currentUser = func() (*user.User, error) { return &user.User{Username: "runner"}, nil }
			t.Cleanup(func() {
				release()
				r.running.Wait()
			})
			lease := testLease("journey", head)
			lease.Role = "journey-runner"
			lease.Slots["vm"] = 2
			lease.TimeLeftMillis = 60_000
			lease.JourneyTimeoutMillis = 5_000
			lease.WorldHoldMillis = 60_000
			lease.JourneySetup = &apiv1.JourneySetup{Nodes: 2, Config: "no cluster yet"}
			lease.JourneyBuild = &apiv1.Command{
				Host: tc.keep,
				Args: testWorldArgv(`
test "$(cat content)" = 'journey head'
test "$(cat ignored/setup)" = preparerefresh
IFS= read -r input || test -n "$input"
output=${input##*"output\":\""}
output=${output%"\"}"}
printf tools > "$output/tool"
printf '{"artifacts":["tool"]}'
`),
			}
			lease.Prepare = &apiv1.Command{Args: testWorldArgv("mkdir -p ignored; printf prepare > ignored/setup")}
			lease.Refresh = &apiv1.Command{Args: testWorldArgv("printf refresh >> ignored/setup")}
			if tc.buildFail {
				lease.JourneyBuild.Args = testWorldArgv("exit 8")
			}
			lease.JourneyUp = &apiv1.Command{Args: testWorldArgv(worldUpScript, worldDocument)}
			if tc.upFail {
				lease.JourneyUp.Args = testWorldArgv("exit 7")
			}
			dir := t.TempDir()
			cleanLog, allowClean := filepath.Join(dir, "clean"), filepath.Join(dir, "allow-clean")
			lease.JourneyClean = &apiv1.Command{Args: testWorldArgv(worldCleanScript, cleanLog)}
			if tc.cleanRetry {
				lease.JourneyClean.Args = testWorldArgv("[[ -f \"$2\" ]]\n"+worldCleanScript, cleanLog, allowClean)
			}
			u := r.units.(*processUnits)
			id := lease.GetAttemptId()
			r.units = &attemptStartObserver{
				units: u,
				beforeStart: func(string) {
					if _, err := r.callerWorld(t.Context(), id); err != nil {
						t.Errorf("harness launched before ready world: %v", err)
					}
				},
			}
			if tc.restartWhileWaiting {
				r.held["agent"] = 1
			}
			receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
			if tc.restartWhileWaiting {
				waitForAttempts(t, r)
				a := r.attempts[id]
				if a.phase != waiting || a.prepared == nil || u.startCount(unitPrefix+id) != 0 {
					t.Fatal("journey did not prepare and wait for an agent slot")
				}
				assertFreeVMSlots(t, r, 0)
				machineDigest := r.machineDigest
				closeWorldRunner(t, r)
				r = reopenWorldRunner(t, r)
				// Adoption releases stale service paths before scheduling.
				waitForAttempts(t, r)
				// Resume scheduling with the other agent slot holder gone.
				r.machineDigest = machineDigest
				receiveOnce(t, r, &apiv1.SyncResponse{Renewed: []*apiv1.Renewal{{
					AttemptId:      id,
					TimeLeftMillis: lease.GetTimeLeftMillis(),
				}}})
			}
			if !tc.buildFail && !tc.upFail {
				waitFor(t, gate.started)
				if got := u.startCount(vmPrefix + id); got != 1 {
					t.Fatalf("journey up started %d times, want once", got)
				}
				order := u.startOrder()
				buildPrefix := checkPrefix
				if lease.JourneyBuild.GetHost() {
					buildPrefix = hostPrefix
				}
				build, up, turn := slices.Index(order, buildPrefix+id), slices.Index(order, vmPrefix+id), slices.Index(order, unitPrefix+id)
				if build < 0 || up <= build || turn <= up {
					t.Fatalf("build/up/turn order: %v", order)
				}
				var input target.UpInput
				if err := json.Unmarshal(u.stdin(vmPrefix+id), &input); err != nil {
					t.Fatal(err)
				}
				artifact := filepath.Join(r.layout.reportsDir(lease.WorkItem, id), "build", "artifacts", "tool")
				if input.ID != id || input.Purpose != target.PurposeJourney ||
					input.Setup != (target.UpSetup{Nodes: 2, Config: "no cluster yet"}) ||
					!filepath.IsAbs(artifact) || !slices.Equal(input.Artifacts, []string{artifact}) {
					t.Fatalf("up input = %+v", input)
				}
				assertWorldText(t, artifact, "tools")
				for i, kind := range []string{"setup", "world", "user"} {
					data, err := json.Marshal(apitransport.WorldCall{Number: uint64(i + 1), Kind: kind})
					if err != nil {
						t.Fatal(err)
					}
					writeTestFile(t, filepath.Join(r.layout.worldReportsDir(lease.WorkItem, id), fmt.Sprintf("%d.json", i+1)), string(data))
				}
				if tc.empty {
					writeTestFile(t, filepath.Join(r.layout.worldReportsDir(lease.WorkItem, id), "4.json"), "")
				}
			}
			release()
			waitForAttempts(t, r)
			result := r.attempts[id].result
			if result.GetOutcome() != tc.outcome || result.GetEnvironmentError() != "" {
				log, _ := os.ReadFile(r.layout.reports(lease.WorkItem, id).log)
				t.Fatalf("result = %v, log = %s", result, log)
			}
			if tc.buildFail || tc.upFail {
				if u.startCount(unitPrefix+id) != 0 || len(result.GetBody()) != 0 {
					t.Fatal("preparation failure launched the harness or produced a body")
				}
				log, err := os.ReadFile(r.layout.reports(lease.WorkItem, id).log)
				op := "journeys.up"
				if tc.buildFail {
					op = "journeys.build"
					if u.startCount(vmPrefix+id) != 0 {
						t.Fatal("failed build started a world")
					}
				}
				if err != nil || !strings.Contains(string(log), op) {
					t.Fatalf("preparation failure log = %q, %v", log, err)
				}
				return
			}
			if tc.keep {
				world, err := r.loadWorld(t.Context(), id)
				if err != nil || !world.kept || world.released || world.vm != 2 ||
					time.Until(world.deadline) <= 0 || time.Until(world.deadline) > time.Minute {
					t.Fatalf("kept world = %+v, %v", world, err)
				}
			}
			if tc.keep || tc.outcome == "failed" {
				assertFreeVMSlots(t, r, 0)
				if u.startCount(vmPrefix+id+".clean") != 0 {
					t.Fatal("clean ran before the failed journey could be judged")
				}
				return
			}
			if tc.cleanRetry {
				world, err := r.loadWorld(t.Context(), id)
				if err != nil || !world.released || world.kept {
					t.Fatalf("world after failed clean = %+v, %v", world, err)
				}
				assertFreeVMSlots(t, r, 0)
				acknowledgeWorldAttempt(t, r, id)
				assertFreeVMSlots(t, r, 0)
				closeWorldRunner(t, r)
				r = reopenWorldRunner(t, r)
				assertFreeVMSlots(t, r, 0)
				writeTestFile(t, allowClean, "")
				r.reconcileWorlds(t.Context())
				assertFreeVMSlots(t, r, 2)
			}
			assertWorldText(t, cleanLog, "{\"live\":[]}\n")
			assertWorldGone(t, r, id)
		})
	}
}
