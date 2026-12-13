package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

type unexpectedGateHarness struct {
	agent.Harness
	t *testing.T
}

func (h unexpectedGateHarness) Prepare(agent.Spec) (agent.Launch, error) {
	h.t.Error("gate prepared a harness")
	return agent.Launch{}, fmt.Errorf("gate has no model turn")
}

func gateRunnerConfig(t *testing.T, sys *leaseTestSystem) Config {
	t.Helper()
	cfg := runnerConfig(t, sys.client, "a-token", unexpectedGateHarness{t: t})
	cfg.Slots["build"] = 2
	cfg.Labels = []string{"null"}
	cfg.RuntimeRoot = t.TempDir()
	var err error
	cfg.Sandbox.Env, err = exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

const gateTestName = "vm/boot"

func gateTarget(script string, host bool, requires, timeout string) []byte {
	return fmt.Appendf(nil, `
[commands]
prepare = ["/bin/sh", "-ec", "mkdir -p ignored; printf prepare > ignored/setup; if test -f content; then printf mutated > content; fi"]
refresh = ["/bin/sh", "-ec", "printf refresh >> ignored/setup"]
check = ["/bin/sh", "-c", "exit 99"]
timeout = "30s"
[environment]
shell = "default"
paths = ["/dev/null"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
priorities = ["p0"]
area_prefix = "area/"
[gates."vm/boot"]
command = ["/bin/sh", "-ec", %q]
host = %t
requires = %s
timeout = %q
paths = ["content", " Whitespace "]
[gates.ci]
checks = [{ base = "*", name = "CI" }]
timeout = "10m"
`, script, host, requires, timeout)
}

func wantGate(t *testing.T, sys *leaseTestSystem, head string) {
	t.Helper()
	if err := sys.leases.Want(controlplane.Job{
		Grant: controlplane.Grant{WorkItem: "1", StartHead: head}, Gate: gateTestName,
	}); err != nil {
		t.Fatal(err)
	}
}

func gateResults(t *testing.T, sys *leaseTestSystem) []controlplane.RecordedGateResult {
	t.Helper()
	results, err := sys.store.GateResults(t.Context(), "1")
	if err != nil {
		t.Fatal(err)
	}
	return results
}

const gateEvidenceScript = `
test "$(cat ignored/setup)" = preparerefresh
test "$SHELL_VAR" = 'from the shell'
IFS= read -r input || test -n "$input"
evidence=${input##*"evidence\":\""}
evidence=${evidence%"\"}"}
test -d "$evidence"
set -- "$evidence"/* "$evidence"/.[!.]*
test ! -e "$1" && test ! -e "$2"
printf '%s\n' "$input" > "$evidence/input"
`

// Reject running on the wrong tree, losing a gate's original definition,
// binding every device, or treating a timeout as an ordinary failed check.
func TestHeadGateThroughAPI(t *testing.T) {
	for _, tc := range []struct {
		status, timeout, script string
		host, device            bool
	}{
		{"pass", "3s", `printf '{"status":"pass","summary":"%s"}' "$(cat content)"`, false, true},
		{"fail", "3s", `printf '{"status":"fail","summary":"%s","failures":[{"name":"boot","path":"content","line":1,"message":"*failed*"}]}' "$(cat content)"
exit 1`, true, false},
		{"error", "1s", `exec sleep 60`, false, false},
	} {
		t.Run(tc.status, func(t *testing.T) {
			sys := startLeaseSystem(t)
			repo := testRepo(t)
			base := repo.commit(t, "main", map[string]string{"content": "base\n"})
			head := repo.commit(t, "topic", map[string]string{"content": "head\n", " Whitespace ": "preserve the filename\n"})
			_ = repo.commit(t, "main", map[string]string{"content": "default\n", "main-only": "not in the head\n"})
			requires := `[]`
			if tc.host || tc.device {
				requires = `["null"]`
			}
			cfg := gateTarget(gateEvidenceScript+tc.script, tc.host, requires, tc.timeout)
			if err := sys.store.RecordTarget(cfg, base); err != nil {
				t.Fatal(err)
			}
			config, _, _ := sys.store.Target()
			wantGate(t, sys, head)

			runnerCfg := gateRunnerConfig(t, sys)
			if tc.host || tc.device {
				unlabelled := runnerCfg
				unlabelled.Token, unlabelled.Root, unlabelled.Labels = "b-token", t.TempDir(), nil
				r := testRunner(t, unlabelled)
				syncOnce(t, r)
				if len(requestOnce(t, r).GetAttempts()) != 0 {
					t.Fatal("runner without the gate label received the lease")
				}
			}
			r := testRunner(t, runnerCfg)
			r.currentUser = func() (*user.User, error) { return &user.User{Username: "runner"}, nil }
			r.loadRole = func(name string) (*roles.Template, error) {
				t.Errorf("gate loaded role %q", name)
				return nil, fmt.Errorf("gate has no role")
			}
			worktree := r.layout.worktree("1")
			writeTestFile(t, filepath.Join(worktree, "content"), "work item\n")
			syncOnce(t, r)
			id := onlyReport(t, r).GetAttemptId()
			lease := r.attempts[id].lease
			if lease.GetStartHead() != head || lease.GetRole() != "" || lease.GetProfile() != "" ||
				lease.GetBrief() != "" || lease.GetCheck() != nil || len(lease.GetGates()) != 0 ||
				lease.GetSlots()["build"] != 1 || len(lease.GetSlots()) != 1 || lease.GetRunGate().GetName() != gateTestName {
				t.Fatalf("gate lease = %v", lease)
			}
			if err := sys.store.RecordTarget(gateTarget("exit 88", !tc.host, `[]`, "20s"), head); err != nil {
				t.Fatal(err)
			}
			waitForAttempts(t, r)
			u := r.units.(*processUnits)
			prefix, unitSlice := checkPrefix, checkSlice
			if tc.host {
				prefix, unitSlice = hostPrefix, hostSlice
			}
			spec := u.spec(prefix + id)
			timeout, err := time.ParseDuration(tc.timeout)
			if err != nil {
				t.Fatal(err)
			}
			if spec.Slice != unitSlice || spec.Runtime != timeout || spec.Dir == worktree || spec.Dir == r.layout.trustedMain() {
				t.Fatalf("gate unit = %+v, result = %v", spec, r.attempts[id].result)
			}
			if tc.host {
				assertRemovalAbsent(t, r.layout.hostRuntime(spec.Name))
			}
			evidence := filepath.Join(r.layout.reportsDir("1", id), "evidence")
			if bound := indexOfRun(spec.Argv, []string{"--bind", evidence, evidence}) >= 0; bound == tc.host {
				t.Fatalf("evidence bind in %s = %t", unitSlice, bound)
			}
			if bound := indexOfRun(spec.Argv, []string{"--dev-bind", "/dev/null", "/dev/null"}) >= 0; bound != tc.device {
				t.Fatalf("device bind in %s = %t, want %t", unitSlice, bound, tc.device)
			}
			written, err := os.ReadFile(filepath.Join(evidence, "input"))
			var input target.GateInput
			if err != nil {
				log, _ := os.ReadFile(spec.Stderr)
				t.Fatalf("gate did not write evidence: %v (log %s)", err, log)
			}
			if err := json.Unmarshal(written, &input); err != nil {
				t.Fatal(err)
			}
			if input.Evidence != evidence || !slices.Equal(input.Changed, []string{" Whitespace ", "content"}) {
				t.Fatalf("gate input = %+v", input)
			}

			uploadOnce(t, r)
			syncRequest := requestOnce(t, r)
			call, cancel := r.apiContext(t.Context())
			defer cancel()
			if _, err := sys.client.Sync(call, syncRequest); err != nil {
				t.Fatal(err)
			}
			results := gateResults(t, sys)
			if len(results) != 1 {
				t.Fatalf("gate results = %+v, want one", results)
			}
			got := results[0]
			if got.AttemptID != id || got.Name != gateTestName || got.Head != head || got.ConfigCommit != base ||
				got.Status != tc.status || got.Environment != newFakeNix(t).id || !reflect.DeepEqual(got.Definition, config.Gates[gateTestName]) {
				t.Fatalf("stored gate result = %+v", got)
			}
			if tc.status == "error" {
				if len(got.Report) != 0 || !strings.Contains(got.Error, "timed out") {
					t.Fatalf("timeout result = %+v", got)
				}
			} else {
				exit := 0
				if tc.status == "fail" {
					exit = 1
				}
				report, err := target.ParseCheckReport(got.Report, exit)
				if err != nil || !strings.HasPrefix(report.Render(""), "head\n") {
					t.Fatalf("gate report = %s (%v), want report from named head", got.Report, err)
				}
				if exit == 1 && (len(report.Failures) != 1 || report.Failures[0].Name != "boot") {
					t.Fatalf("gate failures = %+v", report.Failures)
				}
			}
			key := controlplane.Key{Kind: controlplane.Attempt, ID: id}
			before, err := sys.store.Get(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			// The first response was lost. Sending the same result, including
			// by upload if sync has no room, leaves the attempt unchanged.
			replay := syncRequest.GetAttempts()[0]
			if _, err := sys.client.Upload(call, &apiv1.UploadRequest{
				AttemptId: id, Generation: replay.GetGeneration(),
				Body: &apiv1.UploadRequest_Result{Result: replay.GetResult()},
			}); err != nil {
				t.Fatal(err)
			}
			after, err := sys.store.Get(t.Context(), key)
			if err != nil || after.Revision != before.Revision || len(gateResults(t, sys)) != 1 {
				t.Fatalf("replayed result changed revision %d to %d (%v)", before.Revision, after.Revision, err)
			}
		})
	}
}

func TestGateDevicesMatchRequirements(t *testing.T) {
	paths := []string{"/dev/kvm", "/dev/null"}
	if got := operationDevices(paths, []string{"kvm"}, false); !slices.Equal(got, []string{"/dev/kvm"}) {
		t.Fatalf("devices = %q, want /dev/kvm", got)
	}
	if len(operationDevices(paths, nil, false)) != 0 || len(operationDevices(paths, []string{"kvm"}, true)) != 0 {
		t.Fatal("unrequested or host devices were mounted")
	}
}

// Reject double-counting the build slot, reusing evidence on restart, and
// storing an interrupted command as a gate error.
func TestHeadGateRestartAndStop(t *testing.T) {
	sys := startLeaseSystem(t)
	head := testRepo(t).commit(t, "topic", map[string]string{"content": "head\n"})
	if err := sys.store.RecordTarget(gateTarget(gateEvidenceScript+"exec sleep 60", false, `[]`, "1m"), head); err != nil {
		t.Fatal(err)
	}
	wantGate(t, sys, head)
	cfg := gateRunnerConfig(t, sys)
	r := testRunner(t, cfg)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := r.sync(ctx); err != nil {
		t.Fatal(err)
	}
	id := onlyReport(t, r).GetAttemptId()
	evidence := filepath.Join(r.layout.reportsDir("1", id), "evidence")
	firstWrite := filepath.Join(evidence, "input")
	waitUntil(t, "first gate to write evidence", func() bool {
		_, err := os.Stat(firstWrite)
		return err == nil
	})
	req := requestOnce(t, r)
	if req.GetBuildQueued() || req.GetFreeSlots()["build"] != 1 {
		t.Fatalf("running gate advertised queued=%t free=%v", req.GetBuildQueued(), req.GetFreeSlots())
	}
	writeTestFile(t, filepath.Join(evidence, "stale"), "discard on repeat")
	cancel()
	waitForAttempts(t, r)

	restarted := testRunner(t, cfg)
	if err := restarted.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	syncOnce(t, restarted)
	waitUntil(t, "restarted gate to replace evidence", func() bool {
		_, writeErr := os.Stat(firstWrite)
		_, staleErr := os.Stat(filepath.Join(evidence, "stale"))
		return writeErr == nil && os.IsNotExist(staleErr)
	})
	receiveOnce(t, restarted, &apiv1.SyncResponse{Stop: []string{id}})
	waitForAttempts(t, restarted)
	uploadOnce(t, restarted)
	syncOnce(t, restarted)
	record := sys.check(t, id, measures.StateEnded)
	if record.Outcome != measures.OutcomeStopped || len(gateResults(t, sys)) != 0 {
		t.Fatalf("stopped gate recorded %+v", record)
	}
}

// A command that could not say yields an error in the realised environment.
// A broken shell on the default branch holds the system instead.
func TestHeadGateClassifiesErrors(t *testing.T) {
	for _, tc := range []struct {
		name, script, wantError string
		broken, defaultHead     bool
	}{
		{"invalid report", "printf invalid", "invalid character", false, true},
		{"oversized report", `printf '{"status":"pass","summary":"ok"}%600000s' ""`, "exceeds 524288 bytes", false, true},
		{"abnormal exit", "exit 2", "exited with status 2", false, true},
		{"broken branch shell", "exit 99", "nix log line 100", true, false},
		{"broken default shell", "exit 99", "nix log line 100", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			repo := testRepo(t)
			head := repo.main
			if tc.broken {
				branch := "topic"
				if tc.defaultHead {
					branch = "main"
				}
				head = repo.commit(t, branch, map[string]string{brokenFile: "broken\n"})
			}
			if err := sys.store.RecordTarget(gateTarget(tc.script, false, `[]`, "5s"), head); err != nil {
				t.Fatal(err)
			}
			wantGate(t, sys, head)
			r := testRunner(t, gateRunnerConfig(t, sys))
			syncOnce(t, r)
			id := onlyReport(t, r).GetAttemptId()
			waitForAttempts(t, r)
			uploadOnce(t, r)
			syncOnce(t, r)
			record := sys.check(t, id, measures.StateEnded)
			results := gateResults(t, sys)
			if tc.broken && tc.defaultHead {
				if len(results) != 0 || record.Outcome != measures.OutcomeStopped ||
					!strings.Contains(record.EnvironmentError, tc.wantError) || r.hold == nil {
					t.Fatalf("broken default shell = %+v, results = %+v", record, results)
				}
				return
			}
			if len(results) != 1 || results[0].Status != "error" ||
				!strings.Contains(results[0].Error, tc.wantError) || (results[0].Environment == "") != tc.broken {
				t.Fatalf("gate error = %+v, want %q", results, tc.wantError)
			}
			if !tc.broken {
				input, err := os.ReadFile(filepath.Join(r.layout.reportsDir("1", id), "gate.in"))
				if err != nil || !strings.Contains(string(input), `"changed":[]`) {
					t.Fatalf("input for a head with no diff = %s (%v)", input, err)
				}
			}
		})
	}
}
