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

	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
	"golang.org/x/sys/unix"
)

func TestWorldCommandOnRunner(t *testing.T) {
	// A fresh VM for each call would return 1 both times. The static client
	// must work with only the Agent mounts, and those mounts must reject writes.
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
	bins := t.TempDir()
	probe, client := filepath.Join(bins, "probe"), filepath.Join(bins, "seter-runner")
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
		Name: "operator", Kind: target.KindUser, Tools: []string{"step"},
		Exec: testWorldArgv(`[[ "$3" == step ]]; exec "$1" kvm-step "$2"`, probe, socket),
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
		Profile: sandbox.Agent, Tools: r.cfg.Sandbox, Work: docs, Scratch: t.TempDir(),
		Etc: r.layout.etcDir(), Services: services, WorldRecords: records,
		RunnerBin: client, RunnerCommands: []string{sandboxlayout.WorldCommand},
		Env: sandbox.Env{Vars: map[string]string{"PATH": path}, Closure: strings.Fields(string(closure))},
	}
	args, err := box.Argv([]string{"/bin/sh", "-ec", `
[[ -f /work/flake.lock && ! -e "$1" ]]
if (printf x > /work/canary) || (printf x > /world/canary); then exit 1; fi
world operator step </dev/null
world operator step </dev/null
`, "journey", state})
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
