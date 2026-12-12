//go:build runnerhost && linux

package runner

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	runtimeRoot := os.Getenv("XDG_RUNTIME_DIR")
	if path == "" || closurePath == "" || ca == "" || runtimeRoot == "" {
		t.Fatal("run in the development shell with a systemd user manager and XDG_RUNTIME_DIR set")
	}
	closure, err := os.ReadFile(closurePath)
	if err != nil {
		t.Fatal(err)
	}
	env := sandbox.Env{
		Vars: map[string]string{"PATH": path, "SHELL_VAR": "from the shell"}, Closure: strings.Fields(string(closure)),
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
	cfg := Config{
		Root: root, RuntimeRoot: runtimeRoot, Sandbox: sandbox.Tools{Env: envBin, CABundle: ca},
		Limits: UnitLimits{CPUQuota: "100%", MemoryMax: "512M", TasksMax: 128},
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
	t.Cleanup(func() { _ = r.db.Close() })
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
	runtimeDir := filepath.Join(runtimeRoot, spec.Name)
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
	if _, err := os.Stat(runtimeDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("runtime directory %s should be removed after stop, stat returned %v", runtimeDir, err)
	}

	t.Run("subordinate IDs", func(t *testing.T) {
		if newuidmap == "" || !hasSubordinateIDs(t, account) {
			t.Skip("newuidmap and a subordinate UID range of at least 65536 are required")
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
		if err := errors.Join(u.stop(ctx, spec.Name), u.release(ctx, spec.Name)); err != nil {
			t.Error(err)
		}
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
	return string(out), spec
}

func hasSubordinateIDs(t *testing.T, account *user.User) bool {
	t.Helper()
	data, err := os.ReadFile("/etc/subuid")
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(data)) {
		fields := strings.Split(strings.TrimSpace(line), ":")
		if len(fields) == 3 && (fields[0] == account.Username || fields[0] == account.Uid) {
			if length, err := strconv.ParseUint(fields[2], 10, 64); err == nil && length >= 65536 {
				return true
			}
		}
	}
	return false
}
