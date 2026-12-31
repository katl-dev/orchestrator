//go:build runnerhost && linux

package runner

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/runner/sandbox"
)

func TestHostUnitOnRunner(t *testing.T) {
	// Reject units that inherit the manager's environment or set sandboxing
	// options that prevent setuid tools from mapping subordinate IDs.
	path := os.Getenv("SETER_SANDBOX_TEST_PATH")
	closurePath := os.Getenv("SETER_SANDBOX_TEST_CLOSURE")
	ca := os.Getenv("SETER_IMAGE_CA_BUNDLE")
	if path == "" || closurePath == "" || ca == "" || os.Getenv("XDG_RUNTIME_DIR") == "" {
		t.Fatal("run in the development shell with a systemd user manager and XDG_RUNTIME_DIR set")
	}
	closure, err := os.ReadFile(closurePath)
	if err != nil {
		t.Fatal(err)
	}
	env := sandbox.Env{
		Vars:    map[string]string{"PATH": path, "SHELL_VAR": "from the shell"},
		Closure: strings.Fields(string(closure)),
	}
	if err := env.Check(); err != nil {
		t.Fatal(err)
	}
	envBin, err := exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	runtimeRoot := filepath.Join(root, "runtime")
	cfg := Config{
		Root:        root,
		RuntimeRoot: runtimeRoot,
		Sandbox:     sandbox.Tools{Env: envBin, CABundle: ca},
		Limits:      UnitLimits{CPUQuota: "100%", MemoryMax: "512M", TasksMax: 128},
	}
	newuidmap, _ := exec.LookPath("newuidmap")
	if newuidmap != "" {
		cfg.HostPath = []string{filepath.Dir(newuidmap)}
		path += ":" + cfg.HostPath[0]
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeRunnerState(r) })
	canary := "SETER_HOST_TEST_CANARY_" + rand.Text()
	t.Setenv(canary, "test process")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := systemdCommand(ctx, "systemctl", "--user", "unset-environment", canary); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := systemdCommand(ctx, "systemctl", "--user", "set-environment", canary+"=user manager"); err != nil {
		t.Fatal(err)
	}

	// env -0 would see PWD, SHLVL and _ added by Bash. Read the exact
	// environment the launcher handed to Bash, before shell initialisation.
	out, spec := runHostUnit(t, r, env, `
cat "/proc/$$/environ"
while IFS= read -r line; do
    case "$line" in
        NoNewPrivs:*) printf '%s\n' "$line"; break ;;
    esac
done </proc/self/status
stat -c %a "$XDG_RUNTIME_DIR"
`)
	runtimeDir := filepath.Join(runtimeRoot, "seter-runner", "host", spec.Name)
	split := strings.LastIndexByte(out, 0)
	if split < 0 {
		t.Fatalf("host unit did not report its environment: %q", out)
	}
	got := strings.Split(out[:split], "\x00")
	slices.Sort(got)
	want := wantHostEnvironment(path, filepath.Join(root, "work/wi-1/home"), account.Username,
		ca, filepath.Join(root, "work/wi-1/cache"), runtimeDir)
	if !slices.Equal(got, want) {
		t.Errorf("host environment = %q, want %q", got, want)
	}
	if got := strings.Fields(out[split+1:]); !slices.Equal(got, []string{"NoNewPrivs:", "0", "700"}) {
		t.Errorf("status and runtime directory mode = %q, want NoNewPrivs: 0 and 700", got)
	}
	assertRemovalAbsent(t, runtimeDir)

	t.Run("subordinate IDs", func(t *testing.T) {
		if newuidmap == "" || !hasSubordinateIDs(t, account) {
			t.Skip("newuidmap and subordinate UID and GID ranges of at least 65536 are required")
		}
		out, _ := runHostUnit(t, r, env, "unshare --map-auto --map-root-user true\nprintf 'mapped\\n'")
		if out != "mapped\n" {
			t.Fatalf("unshare output = %q, want a successful mapping", out)
		}
	})
}

func runHostUnit(t *testing.T, r *Runner, env sandbox.Env, script string) (string, unitSpec) {
	t.Helper()
	lease := testLease(rand.Text(), "unused")
	spec, err := r.hostUnit(lease, []string{"bash", "--noprofile", "--norc", "-ec", script}, env, false, os.DevNull, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{spec.Dir, filepath.Dir(spec.Stdout)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	u := systemdUnits{}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := releaseHostUnit(ctx, u, &r.layout, spec.Name); err != nil {
			t.Error(err)
		}
		r.layout.drain(ctx)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := u.start(ctx, spec); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "host unit to become inactive", func() bool {
		state, err := u.state(ctx, spec.Name)
		if err != nil {
			t.Fatal(err)
		}
		if state.Failed {
			log, _ := os.ReadFile(spec.Stderr)
			t.Fatalf("host unit failed (%+v): %s", state, log)
		}
		return !state.Active
	})
	out, err := os.ReadFile(spec.Stdout)
	if err != nil {
		t.Fatal(err)
	}
	if err := releaseHostUnit(ctx, u, &r.layout, spec.Name); err != nil {
		t.Fatal(err)
	}
	return string(out), spec
}

func TestWorldLifecycleOnRunner(t *testing.T) {
	// Reject killing the cgroup when up returns, isolating its state from
	// later units, or leaving a process behind after teardown.
	if os.Getenv("XDG_RUNTIME_DIR") == "" {
		t.Fatal("run in the development shell with a systemd user manager and XDG_RUNTIME_DIR set")
	}
	r, _ := worldFixture(t, systemdUnits{})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	id := "test-" + strings.ToLower(rand.Text())
	dir := r.layout.worldDir(id)
	streams := filepath.Join(dir, "units")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := r.stopWorldUnits(ctx, id); err != nil {
			t.Error(err)
		}
		r.layout.drain(ctx)
	})
	lease := worldLease(t, r, "owner", filepath.Join(t.TempDir(), "clean"))
	lease.JourneyTimeoutMillis = 15_000
	lease.JourneyUp.Args = testWorldArgv(`
(
	while [[ ! -s "$1/request" ]]; do sleep .02; done
	IFS= read -r message <"$1/request"
	printf 'reply:%s\n' "$message" >"$1/reply"
	while :; do sleep 1; done
) &
printf '%s\n' "$!" >"$1/pid"
printf '%s\n' "$2"
`, dir, worldDocument)
	startTestWorld(t, r, lease, id)
	data, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		t.Fatalf("world process PID = %q, %v", data, err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("world process after up: %v", err)
	}
	_, spec, err := r.runWorldCommand(ctx, id, lease.AttemptId, "exchange", testWorldArgv(`
printf 'ping\n' >"$1/request"
while [[ ! -s "$1/reply" ]]; do sleep .02; done
cat "$1/reply"
`, dir), nil, streams, 10*time.Second, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if reply, err := os.ReadFile(spec.Stdout); err != nil || string(reply) != "reply:ping\n" {
		t.Fatalf("world reply = %q, %v", reply, err)
	}
	if err := r.releaseWorld(ctx, id); err != nil {
		t.Fatal(err)
	}
	assertWorldGone(t, r, id)
	waitUntil(t, "world process to be gone", func() bool {
		stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		_, status, _ := strings.Cut(string(stat), ") ")
		// The process has stopped even if its parent has not reaped it.
		return errors.Is(err, os.ErrNotExist) || strings.HasPrefix(status, "Z ")
	})
}

func TestRemoveSubordinateTreeOnRunner(t *testing.T) {
	// Reject stopping after the first walk, running the child without the
	// mapping, or treating its exit status as proof that the tree is gone.
	newuidmap, err := exec.LookPath("newuidmap")
	if err != nil || os.Getuid() == 0 {
		t.Skip("an unprivileged runner user with newuidmap is required")
	}
	newgidmap, err := exec.LookPath("newgidmap")
	if err != nil {
		t.Skip("newgidmap is required")
	}
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if !hasSubordinateIDs(t, account) {
		t.Skip("subordinate UID and GID ranges of at least 65536 are required")
	}
	testPath := os.Getenv("SETER_SANDBOX_TEST_PATH")
	var unshare string
	for _, dir := range filepath.SplitList(testPath) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if unshare, err = exec.LookPath(filepath.Join(dir, "unshare")); err == nil {
			break
		}
	}
	if unshare == "" {
		t.Skip("unshare must be on SETER_SANDBOX_TEST_PATH")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	hostPath := []string{filepath.Dir(newuidmap), filepath.Dir(newgidmap)}
	walk := []string{os.Args[0], "-test.run=^TestRemoveTreeChild$", "--"}
	d := diskLayout{root: t.TempDir()}
	tree := filepath.Join(d.root, "work", "wi-1")
	t.Cleanup(func() {
		d.unshare, d.hostPath, d.walk = unshare, hostPath, walk
		d.cleanup(tree)
		failures, _ := d.removalStatus()
		for _, failure := range failures {
			makeRemovalDue(&d, failure.GetPath())
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		d.drain(ctx)
	})
	dir := filepath.Join(tree, "_build", "d")
	cmd := exec.CommandContext(ctx, unshare, "--map-auto", "--map-root-user", "--", "bash", "--noprofile", "--norc", "-ec", `
mkdir -p "$1"
chmod 755 "$1"
touch "$1/first" "$1/second"
chown -R 1000:1000 "$1"
`, "fixture", dir)
	cmd.Env = []string{"PATH=" + testPath + ":" + strings.Join(hostPath, ":")}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create subordinate-owned tree: %v\n%s", err, output)
	}

	// Release moves the tree to trash. The first drain exposes the unlink error.
	if err := d.remove(tree); err != nil {
		t.Fatal(err)
	}
	assertRemovalAbsent(t, tree)
	d.drain(ctx)
	failures, _ := d.removalStatus()
	if len(failures) != 1 {
		t.Fatalf("ordinary walk failures = %v, want one subordinate-owned tree", failures)
	}
	trashTree := failures[0].GetPath()
	d.unshare, d.hostPath = unshare, hostPath
	d.walk = []string{os.Args[0], "-test.run=^$", "--"}
	makeRemovalDue(&d, trashTree)
	d.drain(ctx)
	if failures, _ := d.removalStatus(); len(failures) != 1 || failures[0].GetPath() != trashTree {
		t.Fatalf("successful child left the tree in place, failures = %v", failures)
	}

	d.walk = walk
	makeRemovalDue(&d, trashTree)
	d.drain(ctx)
	assertRemovalAbsent(t, trashTree)
	if entries, err := os.ReadDir(filepath.Join(d.root, "trash")); err != nil || len(entries) != 0 {
		t.Fatalf("trash after subordinate-ID walk = %v, %v, want empty", entries, err)
	}
	if failures, _ := d.removalStatus(); len(failures) != 0 {
		t.Fatalf("removal failures after subordinate-ID walk = %v", failures)
	}
}

func TestRemoveTreeChild(t *testing.T) {
	if flag.NArg() != 1 {
		t.Skip("requires the path of a tree to remove")
	}
	if err := RemoveTree(t.Context(), flag.Arg(0)); err != nil {
		t.Fatal(err)
	}
}

// Deliberate duplication: hasSubordinateRange in remove.go accepts any usable
// range. Share the check if production needs the same minimum as these fixtures.
func hasSubordinateIDs(t *testing.T, account *user.User) bool {
	t.Helper()
	for _, name := range []string{"/etc/subuid", "/etc/subgid"} {
		data, err := os.ReadFile(name)
		if errors.Is(err, os.ErrNotExist) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for line := range strings.Lines(string(data)) {
			fields := strings.Split(strings.TrimSpace(line), ":")
			if len(fields) == 3 && (fields[0] == account.Username || fields[0] == account.Uid) {
				if length, err := strconv.ParseUint(fields[2], 10, 64); err == nil && length >= 65536 {
					found = true
					break
				}
			}
		}
		if !found {
			return false
		}
	}
	return true
}
