package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/machine"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"golang.org/x/sys/unix"
)

func TestRunnerRuntimeLock(t *testing.T) {
	// Reject per-root locking, taking the lock after startup side effects,
	// inheriting the lock across exec, and using file presence as the lock.
	runtimeDir := t.TempDir()
	lockPath := filepath.Join(runtimeDir, "seter-runner", "lock")
	manager := t.TempDir()
	managerCalls := filepath.Join(manager, "calls")
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!" + sh + "\nprintf '%s\\n' \"$*\" >> \"$SETER_TEST_MANAGER_CALLS\"\n"
	if err := os.WriteFile(filepath.Join(manager, "systemctl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SETER_TEST_MANAGER_CALLS", managerCalls)
	t.Setenv("PATH", manager+string(os.PathListSeparator)+os.Getenv("PATH"))

	synced := make(chan struct{}, 1)
	client := &probeTestClient{sync: func(*apiv1.SyncRequest) (*apiv1.SyncResponse, error) {
		select {
		case synced <- struct{}{}:
		default:
		}
		return &apiv1.SyncResponse{}, nil
	}}
	first, err := New(Config{Root: t.TempDir(), RuntimeRoot: runtimeDir, Client: client})
	if err != nil {
		t.Fatal(err)
	}
	first.observeMachine = func(context.Context) machine.Record { return machine.Record{} }
	stop := runInBackground(t, first)
	lockInfo, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if flags, err := unix.FcntlInt(first.runtimeLock.Fd(), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("lock descriptor flags = %d, %v, want close-on-exec", flags, err)
	}
	waitFor(t, synced)

	other := Config{
		Root: t.TempDir(), RuntimeRoot: runtimeDir,
		Sandbox: sandbox.Tools{Bwrap: "/tools/bwrap", Pasta: "/tools/pasta", CABundle: "/tools/ca-bundle"},
	}
	if _, err := New(other); err == nil || !strings.Contains(err.Error(), lockPath) ||
		!strings.Contains(err.Error(), "another runner of this user is running") {
		t.Errorf("second start error = %v, want contention at %s", err, lockPath)
	}
	if _, err := os.Stat(filepath.Join(other.Root, "state")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("second runner's state directory stat = %v, want absent", err)
	}
	if calls, err := os.ReadFile(managerCalls); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("second runner's systemctl calls = %q, %v, want none", calls, err)
	}

	stop()
	if after, err := os.Stat(lockPath); err != nil || !os.SameFile(lockInfo, after) {
		t.Fatalf("lock file after Run = %v, %v, want the original inode", after, err)
	}
	other.Sandbox = sandbox.Tools{}
	second, err := New(other)
	if err != nil {
		t.Fatalf("start with unheld lock file: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := second.Run(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerRuntimeLockReleasedOnStateOpenFailure(t *testing.T) {
	// Reject holding the per-user lock after New fails to open its state.
	root := filepath.Join(t.TempDir(), "file")
	writeTestFile(t, root, "not a directory")
	cfg := Config{Root: root, RuntimeRoot: t.TempDir()}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "open runner state") {
		t.Fatalf("start with invalid root = %v, want state open error", err)
	}
	cfg.Root = t.TempDir()
	r, err := New(cfg)
	if err != nil {
		t.Fatalf("start after state open error: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.Run(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerRuntimeLockOpenFailure(t *testing.T) {
	// Reject reporting a failure to open the lock file as contention.
	runtimeDir := t.TempDir()
	path := filepath.Join(runtimeDir, "seter-runner", "lock")
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := New(Config{Root: t.TempDir(), RuntimeRoot: runtimeDir})
	if err == nil || !strings.Contains(err.Error(), "lock runner runtime") ||
		!strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "another runner") {
		t.Fatalf("start with a directory at the lock path = %v, want lock failure at %s", err, path)
	}
}
