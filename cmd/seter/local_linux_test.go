package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
)

// Run the actual entry point in a child so we can send a stop signal and
// verify exit status and inherited environment without altering the test process.
func TestSeterProcess(t *testing.T) {
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{os.Args[0]}, os.Args[i+1:]...)
			main()
		}
	}
}

func localProcess(ctx context.Context, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestSeterProcess$", "--"}, args...)...)
	cmd.Env = env
	return cmd
}

func waitLocal(t *testing.T, predicate func() bool) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for !predicate() {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for local command")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func readLocalFile(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

// The process must bind the documented socket, register through it, keep a
// missing store untouched, and remove even unknown SETER_ variables before
// executing a runner command.
func TestLocalCommand(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	// Unix socket paths are limited in length. Use a short runtime directory.
	runtimeDir, err := os.MkdirTemp("", "seter-local-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(runtimeDir) }()
	data := t.TempDir()
	tools := t.TempDir()
	observed := filepath.Join(data, "nix-environment")
	// The runner invokes nix --version while reporting its machine record.
	// Record the actual environment of that command, without running Nix or Git.
	envBin, err := exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	nix := "#!/bin/sh\n" + envBin + " > \"$LOCAL_TEST_OBSERVED\"\nprintf 'nix-test\\n'\n"
	if err := os.WriteFile(filepath.Join(tools, "nix"), []byte(nix), 0o700); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"HOME=" + data,
		"XDG_DATA_HOME=" + data,
		"XDG_RUNTIME_DIR=" + runtimeDir,
		"PATH=" + tools,
		"LOCAL_TEST_OBSERVED=" + observed,
		"SETER_REPOSITORY=o/r",
		"SETER_RUNNER_NAME=local-test",
		"SETER_RUNNER_SLOTS=agent=1",
		"SETER_API_ADDR=ignored",
		"SETER_METRICS_ADDR=127.0.0.1:0",
		"SETER_MAINTAINER_TOKEN=ignored",
		"SETER_RUNNER_TOKEN=ignored",
		"SETER_FUTURE_SECRET=canary",
	}
	storePath := filepath.Join(data, "seter", "seter.db")
	tokenPath := filepath.Join(data, "seter", "token")
	socketPath := filepath.Join(runtimeDir, "seter", "api.sock")
	start := func() (*exec.Cmd, string, <-chan error) {
		t.Helper()
		log, err := os.CreateTemp(data, "local-log-*")
		if err != nil {
			t.Fatal(err)
		}
		cmd := localProcess(ctx, env, "local")
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			_ = log.Close()
			t.Fatal(err)
		}
		_ = log.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd, log.Name(), done
	}
	stop := func(cmd *exec.Cmd, log string, done <-chan error) {
		t.Helper()
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("local stopped: %v\n%s", err, readLocalFile(log))
			}
		case <-ctx.Done():
			t.Fatal("local did not stop")
		}
	}
	cmd, log, done := start()
	waitLocal(t, func() bool { return strings.Contains(readLocalFile(log), "store is missing") })
	if _, err := os.Stat(storePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store on missing startup: %v", err)
	}
	token := readLocalFile(tokenPath)
	if token == "" {
		t.Fatal("maintainer token missing")
	}
	stop(cmd, log, done)

	if output, err := localProcess(ctx, env, "local", "store", "init").CombinedOutput(); err != nil {
		t.Fatalf("store init: %v\n%s", err, output)
	}
	cmd, log, done = start()
	waitLocal(t, func() bool {
		info, err := os.Stat(socketPath)
		return err == nil && info.Mode()&os.ModeSocket != 0 && strings.Contains(readLocalFile(log), "store in use")
	})
	if readLocalFile(tokenPath) != token {
		t.Fatal("maintainer token changed on restart")
	}
	waitLocal(t, func() bool {
		// The Nix observation runs before the first Sync. Wait for the durable
		// registration as observed through the store after the runner reports.
		if !strings.Contains(readLocalFile(observed), "LOCAL_TEST_OBSERVED=") {
			return false
		}
		store, err := controlplane.Open(ctx, storePath, "o/r")
		if err != nil {
			return false
		}
		defer func() { _ = store.Close() }()
		record, err := store.Get(ctx, controlplane.Key{Kind: controlplane.Runner, ID: "local-test"})
		return err == nil && record.Revision > 0
	})
	// Before starting any CLI clients, the registered runner must have an
	// established connection to the API socket. A listener alone would also
	// exist if the runner were bypassing the wire protocol.
	sockets, err := os.ReadFile("/proc/net/unix")
	if err != nil {
		t.Fatal(err)
	}
	connected := false
	for line := range strings.SplitSeq(string(sockets), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 8 && fields[5] == "03" && strings.HasSuffix(line, " "+socketPath) {
			connected = true
			break
		}
	}
	if !connected {
		t.Fatal("the registered runner has no connection through the Unix socket")
	}
	for line := range strings.SplitSeq(readLocalFile(observed), "\n") {
		if strings.HasPrefix(line, "SETER_") {
			t.Fatalf("runner command inherited %s", strings.SplitN(line, "=", 2)[0])
		}
	}
	if output, err := localProcess(ctx, env, "decide").CombinedOutput(); err != nil {
		t.Fatalf("CLI did not connect to local command: %v\n%s", err, output)
	}
	for _, setting := range []string{"SETER_ADDRESS=ignored", "SETER_TOKEN=ignored"} {
		cli := localProcess(ctx, append(append([]string(nil), env...), setting), "decide")
		output, err := cli.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(string(output), "must be set together") {
			t.Fatalf("CLI with %s: %v\n%s", setting, err, output)
		}
	}

	// A second local process must fail at the runner lock and leave the live
	// socket and CLI usable.
	output, err := localProcess(ctx, env, "local").CombinedOutput()
	if err == nil || !strings.Contains(string(output), "another runner of this user is running") {
		t.Fatalf("second local command: %v\n%s", err, output)
	}
	if output, err := localProcess(ctx, env, "decide").CombinedOutput(); err != nil {
		t.Fatalf("second start disturbed the API: %v\n%s", err, output)
	}
	stop(cmd, log, done)

	// A listener failure must end the process, including the runner.
	failedEnv := append(append([]string(nil), env...), "SETER_METRICS_ADDR=invalid")
	output, err = localProcess(ctx, failedEnv, "local").CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(output), "bind metrics") {
		t.Fatalf("local failure: %v\n%s", err, output)
	}
}

func TestLocalRemoveTree(t *testing.T) {
	tree := filepath.Join(t.TempDir(), "tree")
	if err := os.Mkdir(tree, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "file"), []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := localProcess(t.Context(), os.Environ(), "remove-tree", tree).CombinedOutput(); err != nil {
		t.Fatalf("remove-tree: %v\n%s", err, output)
	}
	if _, err := os.Stat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tree still exists: %v", err)
	}
}
