//go:build runnerhost && linux

package runner

import (
	"context"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

func TestWorldCommandOnRunner(t *testing.T) {
	// A fresh VM for each call would return 1 both times. The static client
	// must work with only the Agent mounts, and those mounts must reject writes.
	requireWorldKVM(t)

	r, repo := worldFixture(t, systemdUnits{})
	path := os.Getenv("SETER_SANDBOX_TEST_PATH")
	closure, err := os.ReadFile(os.Getenv("SETER_SANDBOX_TEST_CLOSURE"))
	if err != nil || path == "" || os.Getenv("XDG_RUNTIME_DIR") == "" {
		t.Fatal("run in the development shell with a systemd user manager and XDG_RUNTIME_DIR set")
	}
	r.cfg.Sandbox.Bwrap, err = exec.LookPath("bwrap")
	if err != nil {
		t.Fatal(err)
	}
	r.cfg.Sandbox.Pasta, err = exec.LookPath("pasta")
	if err != nil {
		t.Fatal(err)
	}
	r.cfg.Sandbox.CABundle = os.Getenv("SETER_IMAGE_CA_BUNDLE")
	if err := sandbox.WriteEtc(r.layout.etcDir()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer func() {
		cancel()
		r.running.Wait()
	}()
	probe, client := buildWorldHostClients(t, ctx)

	id := "kvm-" + strings.ToLower(rand.Text())
	state := r.layout.worldDir(id)
	socket := filepath.Join(state, "guest.sock")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := r.stopWorldUnits(ctx, id); err != nil {
			t.Error(err)
		}
		r.layout.drain(ctx)
	})
	lease := worldLease(t, r, "owner", filepath.Join(t.TempDir(), "clean"))
	lease.StartHead, lease.Role = repo.main, "journey-runner"
	lease.JourneyTimeoutMillis = 15_000
	document := worldOutput(t, []string{"flake.lock"}, target.Position{
		Name:  "operator",
		Kind:  target.KindUser,
		Tools: []string{"step"},
		Exec:  testWorldArgv(`[[ "$3" == step ]]; exec "$1" kvm-step "$2"`, probe, socket),
	})
	lease.JourneyUp.Args = testWorldArgv(`
"$1" kvm-serve "$2" &
while [[ ! -S "$2" ]]; do kill -0 "$!" || exit 1; sleep .02; done
printf '%s\n' "$3"
`, probe, socket, document)
	if _, err := r.startWorld(ctx, lease, testWorldInput(id)); err != nil {
		t.Fatal(err)
	}
	docs, err := r.prepareWorldDocs(ctx, lease)
	if err != nil {
		t.Fatal(err)
	}
	services, err := r.startServices(ctx, lease, &roles.Template{Role: lease.Role})
	if err != nil {
		t.Fatal(err)
	}
	records := r.layout.worldReportsDir(lease.WorkItem, lease.AttemptId)
	if err := os.MkdirAll(records, 0o700); err != nil {
		t.Fatal(err)
	}
	box := sandbox.Box{
		Profile:        sandbox.Agent,
		Tools:          r.cfg.Sandbox,
		Work:           docs,
		Scratch:        t.TempDir(),
		Etc:            r.layout.etcDir(),
		Services:       services,
		WorldRecords:   records,
		RunnerBin:      client,
		RunnerCommands: []string{sandboxlayout.WorldCommand},
		Env:            sandbox.Env{Vars: map[string]string{"PATH": path}, Closure: strings.Fields(string(closure))},
	}
	args, err := box.Argv([]string{
		"/bin/sh",
		"-ec",
		`
[[ -f /work/flake.lock && ! -e "$1" ]]
if (printf x > /work/canary) || (printf x > /world/canary); then exit 1; fi
world operator step </dev/null
world operator step </dev/null
`,
		"journey",
		state,
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "call 1\n1\nstatus 0, record /world/1.json\n") ||
		!strings.Contains(string(output), "call 2\n2\nstatus 0, record /world/2.json\n") {
		t.Fatalf("KVM journey: %v\n%s", err, output)
	}
	assertWorldText(t, filepath.Join(records, "1.out"), "1\n")
	assertWorldText(t, filepath.Join(records, "2.out"), "2\n")
	if err := r.releaseWorld(ctx, id); err != nil {
		t.Fatal(err)
	}
}

func requireWorldKVM(t *testing.T) {
	t.Helper()
	if observeKVM() != "usable" {
		t.Skip("usable /dev/kvm required")
	}
	fd, err := unix.Open("/dev/kvm", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("open /dev/kvm: %v", err)
	}
	vm, err := unix.IoctlRetInt(fd, 0xae01) // KVM_CREATE_VM
	_ = unix.Close(fd)
	if err != nil {
		t.Skipf("KVM_CREATE_VM: %v", err)
	}
	_ = unix.Close(vm)
}

func buildWorldHostClients(t *testing.T, ctx context.Context) (probe, client string) {
	t.Helper()
	bins := t.TempDir()
	probe, client = filepath.Join(bins, "probe"), filepath.Join(bins, "seter-runner")
	for _, build := range [][]string{
		{"build", "-tags", "runnerhost", "-o", probe, "./sandbox/internal/sandboxprobe"},
		{"build", "-o", client, "../cmd/seter-runner"},
	} {
		cmd := exec.CommandContext(ctx, "go", build...)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", build[len(build)-1], err, output)
		}
	}

	return probe, client
}

type developmentWorldHarness struct{ agent.Harness }

func (developmentWorldHarness) Prepare(agent.Spec) (agent.Launch, error) {
	result := rolestest.Implementer(map[string]any{
		"summary": "Explore a development world.",
		"commit":  map[string]string{"subject": "Explore development world", "body": "Test the setup position."},
	})
	return agent.Launch{Argv: []string{
		"/bin/sh",
		"-ec",
		`
printf 'edited in sandbox\n' > local-edit
opened=$(world open --setup 'development fixture' </dev/null)
printf '%s\n' "$opened" >&2
case "$opened" in *'setup (setup): step'*) ;; *) exit 3 ;; esac
answer=$(world setup step </dev/null)
printf '%s\n' "$answer" >&2
case "$answer" in *$'\n1\nstatus 0, record /world/2.json'*) ;; *) exit 4 ;; esac
printf '%s\n' 'DEVELOPMENT VM REACHED' >&2
printf '%s\n' '{"Kind":"result","Result":` + result + `}' '{"Kind":"end","End":"done"}'
`,
	}}, nil
}

func TestDevelopmentWorldOnRunner(t *testing.T) {
	requireWorldKVM(t)
	if _, err := os.Stat("/dev/net/tun"); err != nil {
		t.Skipf("the Agent profile needs /dev/net/tun: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	probe, binary := buildWorldHostClients(t, ctx)
	path, closureFile := os.Getenv("SETER_SANDBOX_TEST_PATH"), os.Getenv("SETER_SANDBOX_TEST_CLOSURE")
	closure, err := os.ReadFile(closureFile)
	if err != nil || path == "" || len(strings.Fields(string(closure))) == 0 {
		t.Fatal("run in the development shell")
	}
	tool := func(name string) string {
		t.Helper()
		p, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := runnerConfig(t, &uploadClient{}, "a-token", developmentWorldHarness{fake.New("", nil)})
	cfg.Root = servicesRoot(t)
	cfg.RuntimeRoot = t.TempDir()
	cfg.Slots["vm"] = 1
	cfg.Sandbox = sandbox.Tools{Bwrap: tool("bwrap"), Pasta: tool("pasta"), CABundle: os.Getenv("SETER_IMAGE_CA_BUNDLE"), Env: tool("env")}
	r := testRunner(t, cfg)
	r.executable = binary
	r.units.(*processUnits).realSandbox = true
	paths := strings.Fields(string(closure))
	r.nix = (&fakeNix{config: nixConfigOK, id: paths[0], vars: map[string]string{"PATH": path}, closure: paths}).run
	lease := testLease("development-kvm-"+strings.ToLower(rand.Text()), testRepo(t).main)
	lease.Role, lease.RoundLimit = "implementer", 1
	lease.Check = requestShell(`printf '%s\n' '{"status":"pass","summary":"green","failures":[]}'`)
	lease.JourneyBuild = requestShell(developmentBuild)
	lease.JourneyTimeoutMillis = 20_000
	id := developmentID(lease.AttemptId)
	socket := filepath.Join(r.layout.worldDir(id), "guest.sock")
	execStep := testWorldArgv(`[[ "$3" == step ]]; exec "$1" kvm-step "$2"`, probe, socket)
	document := worldOutput(t, []string{},
		target.Position{Name: "operator", Kind: target.KindUser, Exec: execStep, Tools: []string{"step"}},
		target.Position{Name: "world", Kind: target.KindWorld, Exec: execStep, Tools: []string{"step"}},
		target.Position{Name: "setup", Kind: target.KindSetup, Exec: execStep, Tools: []string{"step"}},
	)
	lease.JourneyUp = &apiv1.Command{Args: testWorldArgv(`
"$1" kvm-serve "$2" &
while [[ ! -S "$2" ]]; do kill -0 "$!" || exit 1; sleep .02; done
printf '%s\n' "$3"
`, probe, socket, document)}
	cleanLog := filepath.Join(t.TempDir(), "clean")
	lease.JourneyClean = &apiv1.Command{Args: testWorldArgv(worldCleanScript, cleanLog)}
	if err := r.receive(ctx, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}}); err != nil {
		t.Fatal(err)
	}
	waitForAttempts(t, r)
	report := readTestFile(t, r.layout.reports(lease.WorkItem, lease.AttemptId).log)
	if !strings.Contains(report, "DEVELOPMENT VM REACHED") {
		t.Fatalf("implementer did not reach VM through setup position:\n%s", report)
	}
	assertWorldText(t, filepath.Join(r.layout.worldReportsDir(lease.WorkItem, lease.AttemptId), "2.out"), "1\n")
	assertWorldGone(t, r, id)
	assertWorldText(t, cleanLog, "{\"live\":[]}\n")
}
