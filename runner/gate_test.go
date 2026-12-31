package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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
	"github.com/katl-dev/orchestrator/runner/sandbox"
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
[priority]
field = "Priority"
options = ["p0"]
[labels]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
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
		Grant: controlplane.Grant{
			WorkItem:  "1",
			StartHead: head,
			Inputs:    controlplane.LeaseInputs{KindInputs: controlplane.GateWant{Name: gateTestName}},
		},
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
		{"pass", "3.0005s", `printf '{"status":"pass","summary":"%s"}' "$(cat content)"`, false, true},
		{
			"fail",
			"3s",
			`printf '{"status":"fail","summary":"%s","failures":[{"name":"boot","path":"content","line":1,"message":"*failed*"}]}' "$(cat content)"
exit 1`,
			true,
			false,
		},
		{"error", "1s", `exec sleep 60`, false, false},
	} {
		t.Run(tc.status, func(t *testing.T) {
			sys := startLeaseSystem(t)
			repo := testRepo(t)
			release := repo.commit(t, "release/1", map[string]string{"release-only": "different base\n"})
			base := repo.commit(t, "main", map[string]string{"content": "base\n", "new-boot-test": "covered on release\n"})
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
			if err := sys.leases.Want(controlplane.Job{
				Grant: controlplane.Grant{
					WorkItem:  "1",
					StartHead: head,
					Inputs: controlplane.LeaseInputs{KindInputs: controlplane.GateWant{
						Name:         gateTestName,
						Base:         release,
						ConfigCommit: base,
					}},
				},
			}); err != nil {
				t.Fatal(err)
			}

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
			if lease.GetStartHead() != head || lease.GetGateBase() != release || lease.GetRole() != "" || lease.GetProfile() != "" ||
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
			if input.Evidence != evidence || !slices.Equal(input.Changed, []string{" Whitespace ", "content", "new-boot-test"}) {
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
				AttemptId:  id,
				Generation: replay.GetGeneration(),
				Body:       &apiv1.UploadRequest_Result{Result: replay.GetResult()},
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

// Reject letting per-run paths, unit names or the head hide a repeated error,
// and losing the diagnostic that distinguishes different errors.
func TestHeadGateComparesMechanicalDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, extraLog, want string
		host, releaseError   bool
	}{
		{name: "sandbox"},
		{name: "host runtime", host: true, extraLog: `printf '%s\n' "$XDG_RUNTIME_DIR/podman.sock" >&2`, want: "<runtime>/podman.sock"},
		{name: "unit manager", releaseError: true, want: "release unit " + checkPrefix + "<attempt>.service: manager unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertComparableGateErrors(t, tc.host, tc.releaseError, tc.extraLog, tc.want)
		})
	}
}

// Reject retaining attempt IDs in scratch creation and removal errors.
func TestHeadGateComparesScratchErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile sandbox.Profile
		cause   string
	}{
		{name: "check creation", profile: sandbox.Check, cause: "permission denied"},
		{name: "fetch removal under symlinked root", profile: sandbox.Fetch, cause: "mount table unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.profile == sandbox.Check && os.Geteuid() == 0 {
				t.Skip("root can create scratch under a directory with mode 0500")
			}
			cfg := gateRunnerConfig(t, startLeaseSystem(t))
			var prepare *apiv1.Command
			if tc.profile == sandbox.Fetch {
				link := filepath.Join(t.TempDir(), "runner")
				if err := os.Symlink(cfg.Root, link); err != nil {
					t.Fatal(err)
				}
				cfg.Root = link
				prepare = &apiv1.Command{Args: []string{"/bin/true"}}
			}
			r := testRunner(t, cfg)
			if err := r.layout.ensureMirror(t.Context(), cfg.Remote); err != nil {
				t.Fatal(err)
			}

			const item = "1"
			if tc.profile == sandbox.Check {
				if err := os.MkdirAll(r.layout.workDir(item), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(filepath.Join(r.layout.workDir(item), "tmp"), 0o500); err != nil {
					t.Fatal(err)
				}
			} else {
				r.layout.mountinfo = func() (string, error) { return "", errors.New(tc.cause) }
			}

			gate := &apiv1.Gate{
				Name:          gateTestName,
				Command:       &apiv1.Command{Args: []string{"/bin/true"}},
				TimeoutMillis: 5000,
			}
			var diagnostics [2]string
			for i, id := range []string{strings.Repeat("a", 32), strings.Repeat("b", 32)} {
				if tc.profile == sandbox.Fetch {
					scratch := r.layout.scratchDir(item, string(tc.profile)+"-"+id)
					if err := os.MkdirAll(scratch, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				lease := &apiv1.Lease{
					AttemptId:            id,
					WorkItem:             item,
					StartHead:            testRepo(t).main,
					CommandTimeoutMillis: 10000,
					Prepare:              prepare,
					RunGate:              gate,
				}
				outcome := r.runHeadGate(t.Context(), lease, sandbox.Env{}, nil)
				result, ok := outcome.step.(*apiv1.GateResult)
				if outcome.err != nil || !ok || result.GetStatus() != "error" {
					t.Fatalf("gate outcome = %+v, want an error GateResult", outcome)
				}
				diagnostics[i] = result.GetError()
			}
			if diagnostics[0] != diagnostics[1] {
				t.Fatalf("gate errors differ across attempts:\n%s\n%s", diagnostics[0], diagnostics[1])
			}
			for _, want := range []string{"tmp/" + string(tc.profile) + "-<attempt>", tc.cause} {
				if !strings.Contains(diagnostics[0], want) {
					t.Errorf("gate error = %q, missing %q", diagnostics[0], want)
				}
			}
		})
	}
}

// Reject resolving the root before it exists or accepting Git's metadata path
// while binding the mirror at a different path in the Check sandbox.
func TestHeadGateWithSymlinkedRunnerRoot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		newRoot bool
	}{
		{name: "symlink to existing root"},
		{name: "new root under symlinked parent", newRoot: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sys := startLeaseSystem(t)
			repo := testRepo(t)
			head := repo.commit(t, "topic", map[string]string{"content": "head\n"})
			script := gateEvidenceScript + `
cp .git "$evidence/git-link"
printf '{"status":"pass","summary":"gate passed"}'`
			if err := sys.store.RecordTarget(gateTarget(script, false, `[]`, "5s"), repo.main); err != nil {
				t.Fatal(err)
			}
			wantGate(t, sys, head)

			cfg := gateRunnerConfig(t, sys)
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(cfg.Root, link); err != nil {
				t.Fatal(err)
			}
			cfg.Root = link
			if tc.newRoot {
				cfg.Root = filepath.Join(link, "runner")
			}
			r := testRunner(t, cfg)
			syncOnce(t, r)
			waitForAttempts(t, r)
			uploadOnce(t, r)
			syncOnce(t, r)

			results := gateResults(t, sys)
			if len(results) != 1 || results[0].Status != "pass" || results[0].Head != head {
				t.Fatalf("stored gate results = %+v, want a pass on %s", results, head)
			}
			id := results[0].AttemptID
			gitLink, err := os.ReadFile(filepath.Join(r.layout.reportsDir("1", id), "evidence", "git-link"))
			if err != nil {
				t.Fatal(err)
			}
			gitDir, ok := strings.CutPrefix(strings.TrimSuffix(string(gitLink), "\n"), "gitdir: ")
			worktrees := filepath.Dir(gitDir)
			if !ok || !filepath.IsAbs(gitDir) || filepath.Base(worktrees) != "worktrees" {
				t.Fatalf("checkout .git = %q, want linked metadata under an absolute mirror path", gitLink)
			}
			mirror := filepath.Dir(worktrees)
			// The fake unit manager runs without mounts, so verify the bind the real unit needs.
			spec := r.units.(*processUnits).spec(checkPrefix + id)
			if indexOfRun(spec.Argv, []string{"--ro-bind", mirror, mirror}) < 0 {
				t.Fatalf("Check argv = %q, missing read-only bind at %q from checkout .git", spec.Argv, mirror)
			}
		})
	}
}

func assertComparableGateErrors(t *testing.T, host, releaseError bool, extraLog, extraWant string) {
	t.Helper()
	sys := startLeaseSystem(t)
	repo := testRepo(t)
	first := repo.commit(t, "first", map[string]string{"content": "first\n"})
	second := repo.commit(t, "second", map[string]string{"content": "second\n"})
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	r := testRunner(t, gateRunnerConfig(t, sys))
	r.currentUser = func() (*user.User, error) { return &user.User{Username: "runner"}, nil }
	if releaseError {
		r.units = gateReleaseErrorUnits{r.units}
	}
	run := func(head, diagnostic string) controlplane.RecordedGateResult {
		t.Helper()
		script := gateEvidenceScript + fmt.Sprintf(`
head=$(%q rev-parse HEAD)
printf 'worktree: %%s\nevidence: %%s\nhead: %%s\n%%s\n' "$PWD" "$evidence" "$head" %q >&2
%s
exit 2`, git, diagnostic, extraLog)
		requires := `[]`
		if host {
			requires = `["null"]`
		}
		if err := sys.store.RecordTarget(gateTarget(script, host, requires, "5s"), repo.main); err != nil {
			t.Fatal(err)
		}
		wantGate(t, sys, head)
		syncOnce(t, r)
		waitForAttempts(t, r)
		uploadOnce(t, r)
		syncOnce(t, r)
		results := gateResults(t, sys)
		if len(results) == 0 {
			t.Fatal("gate stored no result")
		}
		result := results[len(results)-1]
		if result.Status != "error" || result.Head != head {
			t.Fatalf("stored gate result = %+v, want an error on %s", result, head)
		}
		for _, want := range []string{"gate could not run.", "worktree: ", "evidence: <reports>/evidence", "head: <head>", diagnostic, extraWant} {
			if !strings.Contains(result.Error, want) {
				t.Fatalf("gate error = %q, missing %q", result.Error, want)
			}
		}
		if _, err := sys.store.SettleApplied(t.Context(), result.AttemptID); err != nil {
			t.Fatal(err)
		}
		return result
	}
	a := run(first, "missing dependency")
	b := run(second, "missing dependency")
	c := run(second, "unsupported dependency version")
	if a.AttemptID == b.AttemptID || b.AttemptID == c.AttemptID || a.Error != b.Error || b.Error == c.Error {
		t.Fatalf("gate errors = %q, %q, %q, want the first two equal and the third different", a.Error, b.Error, c.Error)
	}
}

type gateReleaseErrorUnits struct{ units }

func (u gateReleaseErrorUnits) release(ctx context.Context, name string) error {
	if err := u.units.release(ctx, name); err != nil {
		return err
	}
	if strings.HasPrefix(name, checkPrefix) {
		return fmt.Errorf("release unit %s.service: manager unavailable", name)
	}
	return nil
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

// Reject accepting unused device paths or reporting the refusal as a gate result.
func TestHeadGateRefusesInvalidDeviceObjects(t *testing.T) {
	dir, err := os.MkdirTemp("/dev/shm", "seter-device-")
	if err != nil {
		t.Skipf("no writable /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "socket")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	file := filepath.Join(dir, "file")
	writeTestFile(t, file, "")

	for _, device := range []struct{ name, path string }{
		{"socket", socket},
		{"directory", dir},
		{"file", file},
	} {
		for _, host := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/host=%t", device.name, host), func(t *testing.T) {
				sys := startLeaseSystem(t)
				head := testRepo(t).main
				script := gateEvidenceScript + `printf '{"status":"pass","summary":"ran"}'`
				cfg := strings.Replace(string(gateTarget(script, host, `[]`, "5s")),
					`paths = ["/dev/null"]`, fmt.Sprintf("paths = [%q]", device.path), 1)
				if err := sys.store.RecordTarget([]byte(cfg), head); err != nil {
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
				if record.Outcome != measures.OutcomeFailed || len(results) != 0 || r.hold != nil {
					t.Errorf("invalid device ended as %q, gate results = %+v, hold = %v", record.Outcome, results, r.hold)
				}
				log, err := os.ReadFile(r.layout.reports("1", id).log)
				if err != nil || !strings.Contains(string(log), "configuration error: environment.paths") {
					t.Errorf("invalid device diagnostic = %q (%v)", log, err)
				}
				marker := filepath.Join(r.layout.reportsDir("1", id), "evidence", "input")
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Errorf("gate evidence marker should be absent, stat error = %v", err)
				}
			})
		}
	}
}

// Returning Git's nil path list would encode an empty gate input as null.
func TestGateChangedPathsReturnsEmptyList(t *testing.T) {
	repo := testRepo(t)
	r := &Runner{layout: diskLayout{root: t.TempDir()}}
	if err := r.layout.ensureMirror(t.Context(), repo.remote); err != nil {
		t.Fatal(err)
	}
	changed, err := r.gateChangedPaths(t.Context(), "", repo.main)
	if err != nil || changed == nil || len(changed) != 0 {
		t.Fatalf("gateChangedPaths = %#v, %v, want a non-nil empty list", changed, err)
	}
}

// A deleted pathname still appears in the diff. Replacing invalid bytes
// with Unicode replacement characters would send the wrong input to the gate.
func TestHeadGateRefusesNonUTF8ChangedPath(t *testing.T) {
	sys := startLeaseSystem(t)
	repo := testRepo(t)
	const path = "invalid-\xff"
	base := repo.commit(t, "main", map[string]string{path: "base\n"})
	fixtureGit(t, repo.source, "checkout", "-b", "topic")
	fixtureGit(t, repo.source, "rm", "--", path)
	fixtureGit(t, repo.source, "commit", "-m", "delete file")
	fixtureGit(t, repo.source, "push", repo.remote, "HEAD:refs/heads/topic")
	head := strings.TrimSpace(fixtureGit(t, repo.source, "rev-parse", "HEAD"))
	if err := sys.store.RecordTarget(gateTarget(`printf '{"status":"pass","summary":"ran"}'`, false, `[]`, "5s"), base); err != nil {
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
	if record.Outcome != measures.OutcomeFailed || len(gateResults(t, sys)) != 0 ||
		r.units.(*processUnits).startCount(checkPrefix+id) != 0 {
		t.Fatalf("gate with a non-UTF-8 path ended as %q and stored %+v", record.Outcome, gateResults(t, sys))
	}
	log, err := os.ReadFile(r.layout.reports("1", id).log)
	if err != nil || !strings.Contains(string(log), fmt.Sprintf("%q is not UTF-8", path)) {
		t.Fatalf("gate diagnostic = %q (%v)", log, err)
	}
}

// Location validation must ignore generated files and line counts changed by
// the command. It must still accept a deleted checkout file whose committed
// blob contains a long line and a final line without a newline.
func TestHeadGateReportUsesCommittedLocations(t *testing.T) {
	sys := startLeaseSystem(t)
	repo := testRepo(t)
	if err := os.Mkdir(filepath.Join(repo.source, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	head := repo.commit(t, "topic", map[string]string{
		"nested/gone[1]": strings.Repeat("a", 128<<10) + "\nlast line",
		"extended":       "original\n",
	})
	const script = `
rm 'nested/gone[1]'
printf 'line\nline\n' >> extended
printf 'generated\n' > ignored/generated.go
printf '%s' '{"status":"fail","summary":"some failures","failures":[
 {"name":"head","path":"nested/gone[1]","line":2,"message":"present in head"},
 {"name":"past end","path":"extended","line":2,"message":"extra line"},
 {"name":"generated","path":"ignored/generated.go","line":1,"message":"untracked"}
]}'
exit 1
`
	if err := sys.store.RecordTarget(gateTarget(script, false, `[]`, "5s"), repo.main); err != nil {
		t.Fatal(err)
	}
	wantGate(t, sys, head)
	r := testRunner(t, gateRunnerConfig(t, sys))
	syncOnce(t, r)
	waitForAttempts(t, r)
	uploadOnce(t, r)
	syncOnce(t, r)
	results := gateResults(t, sys)
	if len(results) != 1 || results[0].Status != "fail" {
		t.Fatalf("gate results = %+v, want a failure report", results)
	}
	var report struct {
		Failures []struct {
			Name, Path string
			Line       int
		}
	}
	if err := json.Unmarshal(results[0].Report, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Failures) != 3 {
		t.Fatalf("failures = %+v, want all three", report.Failures)
	}
	for _, failure := range report.Failures {
		if failure.Name == "head" {
			if failure.Path != "nested/gone[1]" || failure.Line != 2 {
				t.Errorf("committed location lost: %+v", failure)
			}
		} else if failure.Path != "" || failure.Line != 0 {
			t.Errorf("accepted a location from the modified checkout: %+v", failure)
		}
	}
}

// A fractional-millisecond lease must start a unit with its configured
// runtime. systemd must receive a positive limit at its timer resolution.
func TestHeadGatePreservesSubMillisecondTimeout(t *testing.T) {
	sys := startLeaseSystem(t)
	head := testRepo(t).main
	const timeout = 500123 * time.Nanosecond
	if err := sys.store.RecordTarget(gateTarget("exec sleep 60", false, `[]`, timeout.String()), head); err != nil {
		t.Fatal(err)
	}
	wantGate(t, sys, head)
	r := testRunner(t, gateRunnerConfig(t, sys))
	syncOnce(t, r)
	id := onlyReport(t, r).GetAttemptId()
	waitForAttempts(t, r)
	spec := r.units.(*processUnits).spec(checkPrefix + id)
	if spec.Runtime != timeout || !slices.Contains(systemdRunArgs(spec), "RuntimeMaxSec=501us") {
		t.Fatalf("gate unit runtime = %v, args = %q", spec.Runtime, systemdRunArgs(spec))
	}
	uploadOnce(t, r)
	syncOnce(t, r)
	results := gateResults(t, sys)
	if len(results) != 1 || results[0].Status != "error" || !strings.Contains(results[0].Error, "timed out") {
		t.Fatalf("gate results = %+v, want a timed-out gate", results)
	}
}
