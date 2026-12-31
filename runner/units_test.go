package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type processUnits struct {
	mu          sync.Mutex
	processes   map[string]*testProcess
	starts      map[string]int
	order       []string
	specs       map[string]unitSpec
	stdins      map[string][]byte
	realSandbox bool
}

type testProcess struct {
	cmd   *exec.Cmd
	state unitState
	done  chan struct{}
}

type transientUnitObservation struct {
	units
	lost bool
}

func (u *transientUnitObservation) state(ctx context.Context, name string) (unitState, error) {
	if !u.lost {
		u.lost = true
		return unitState{}, errors.New("temporary manager read failure")
	}
	return u.units.state(ctx, name)
}

// A lost state observation must not abort a healthy command or start it again.
func TestRunCommandRetriesUnitObservation(t *testing.T) {
	dir := t.TempDir()
	manager := newProcessUnits(t)
	u := &transientUnitObservation{units: manager}
	r := Runner{units: u, poll: time.Millisecond}
	spec := unitSpec{
		Name:    "check",
		Dir:     dir,
		Stdin:   os.DevNull,
		Stdout:  filepath.Join(dir, "stdout"),
		Stderr:  filepath.Join(dir, "stderr"),
		Argv:    []string{"/bin/sh", "-c", "sleep .2; printf done; exit 1"},
		Runtime: time.Second,
	}
	state, err := r.runCommand(t.Context(), spec)
	if err != nil || state.ExitStatus != 1 || !u.lost || manager.startCount(spec.Name) != 1 {
		t.Fatalf("command state = %+v, %v, want one command to run to completion", state, err)
	}
	if data, err := os.ReadFile(spec.Stdout); err != nil || string(data) != "done" {
		t.Fatalf("command output = %q, %v, want completion", data, err)
	}
}

func TestHostSweepObservesUnitAfterStopTimeout(t *testing.T) {
	// Reject unbounded calls and repeating a stop without first checking
	// whether the manager already finished it.
	for _, tc := range []struct {
		name        string
		stillActive bool
		want        []string
	}{
		{"stop completed", false, []string{"list", "state", "stop", "list", "state", "release"}},
		{"stop still needed", true, []string{"list", "state", "stop", "list", "state", "stop", "release"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &hostSweepUnits{t: t, active: true, stillActive: tc.stillActive}
			if err := sweepHostUnits(t.Context(), u, &diskLayout{}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(u.calls, tc.want) {
				t.Errorf("manager calls = %v, want %v", u.calls, tc.want)
			}
		})
	}
}

func TestHostSweepRemovesRuntimeDirectories(t *testing.T) {
	// Reject relying on systemd or a plain unlink to empty a read-only tree,
	// leaving runtime directories for units the manager no longer knows, and
	// removing the runner's lock while sweeping its runtime directory.
	d := diskLayout{root: t.TempDir(), runtimeRoot: filepath.Join(t.TempDir(), "seter-runner")}
	lockPath := filepath.Join(d.runtimeRoot, "lock")
	writeTestFile(t, lockPath, "")
	listed, gone := d.hostRuntime(orphanHostUnit), d.hostRuntime("seter-host-gone")
	locked := filepath.Join(listed, "locked")
	writeTestFile(t, filepath.Join(locked, "file"), "runtime state")
	writeTestFile(t, filepath.Join(gone, "file"), "orphaned state")
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = makeDirsWritable(d.runtimeRoot) })

	u := &hostSweepUnits{t: t, active: true, lost: true}
	if err := sweepHostUnits(t.Context(), u, &d); err != nil {
		t.Fatal(err)
	}
	if want := []string{"list", "state", "stop", "release"}; !slices.Equal(u.calls, want) {
		t.Errorf("manager calls = %v, want %v", u.calls, want)
	}
	assertRemovalAbsent(t, listed)
	assertRemovalAbsent(t, gone)
	trash := filepath.Join(d.runtimeRoot, "trash")
	if entries, err := os.ReadDir(trash); err != nil || len(entries) != 2 {
		t.Fatalf("runtime trash = %v, %v, want two queued trees", entries, err)
	}
	d.drain(t.Context())
	if entries, err := os.ReadDir(trash); err != nil || len(entries) != 0 {
		t.Errorf("runtime trash after drain = %v, %v, want empty", entries, err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Errorf("runner lock after host sweep and drain: %v", err)
	}
}

func TestHostSweepRejectsSymlinkedRuntimeRoot(t *testing.T) {
	// Following the runtime directory symlink would attempt cleanup of an
	// orphan even though the remover refuses to traverse the symlink.
	d := diskLayout{root: t.TempDir(), runtimeRoot: t.TempDir()}
	outside := t.TempDir()
	file := filepath.Join(outside, "seter-host-gone", "file")
	writeTestFile(t, file, "runtime state")
	if err := os.Symlink(outside, d.hostRuntimes()); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	if err := sweepHostUnitsOnce(t.Context(), newProcessUnits(t), &d); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "release runner directory") || len(d.removal.retries) != 0 {
		t.Fatalf("attempted removal through symlinked runtime root: %s", &log)
	}
	if !strings.Contains(log.String(), "read host unit runtime directories") {
		t.Errorf("missing runtime root warning: %s", &log)
	}
	if got, err := os.Readlink(d.hostRuntimes()); err != nil || got != outside {
		t.Errorf("host runtimes = %q, %v, want symlink to %s", got, err, outside)
	}
	if got := readTestFile(t, file); got != "runtime state" {
		t.Errorf("runtime file = %q", got)
	}
}

type hostSweepUnits struct {
	units
	t                         *testing.T
	active, stillActive, lost bool
	calls                     []string
	previous                  context.Context
}

const orphanHostUnit = "seter-host-orphan"

func (u *hostSweepUnits) called(ctx context.Context, call, name, wantName string) {
	u.t.Helper()
	if name != wantName {
		u.t.Fatalf("%s called for %q, want %q", call, name, wantName)
	}
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > hostManagerTimeout {
		u.t.Fatalf("%s has no manager call deadline", call)
	}
	if u.previous != nil && u.previous.Err() == nil {
		u.t.Fatalf("%s was called before the previous call's context was cancelled", call)
	}
	u.previous = ctx
	u.calls = append(u.calls, call)
}

func (u *hostSweepUnits) list(ctx context.Context, prefix string) ([]string, error) {
	u.called(ctx, "list", prefix, hostPrefix)
	return []string{orphanHostUnit}, nil
}

func (u *hostSweepUnits) state(ctx context.Context, name string) (unitState, error) {
	u.called(ctx, "state", name, orphanHostUnit)
	return unitState{Active: u.active}, nil
}

func (u *hostSweepUnits) stop(ctx context.Context, name string) error {
	u.called(ctx, "stop", name, orphanHostUnit)
	if !u.lost {
		u.lost = true
		u.active = u.stillActive
		return context.DeadlineExceeded
	}
	u.active = false
	return nil
}

func (u *hostSweepUnits) release(ctx context.Context, name string) error {
	u.called(ctx, "release", name, orphanHostUnit)
	if u.active {
		u.t.Fatal("release called for an active unit")
	}
	return nil
}

func newProcessUnits(t *testing.T) *processUnits {
	t.Helper()
	u := &processUnits{
		processes: make(map[string]*testProcess),
		starts:    make(map[string]int),
		specs:     make(map[string]unitSpec),
		stdins:    make(map[string][]byte),
	}
	t.Cleanup(func() {
		names, _ := u.list(context.Background(), "")
		for _, name := range names {
			if err := u.stop(context.Background(), name); err != nil {
				t.Error(err)
			}
		}
	})
	return u
}

// Deliberate duplication: runUnit in internal/local/internal/testdata/machine
// opens the same unit streams. Share that setup if both suites use one unit fixture.
func (u *processUnits) start(_ context.Context, spec unitSpec) error {
	info, err := os.Stat(spec.Stdin)
	if err != nil {
		return err
	}
	var stdin []byte
	// Capture regular inputs before launch so tests can inspect them after
	// cleanup. A probe's stdin pipe receives its input after the unit starts.
	if info.Mode().IsRegular() {
		stdin, err = os.ReadFile(spec.Stdin)
		if err != nil {
			return err
		}
	}
	in, err := os.Open(spec.Stdin)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(spec.Stdout, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	log, err := os.OpenFile(spec.Stderr, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()

	// Setsid keeps the test unit and its descendants independent of the runner.
	// A sandboxed argv runs as bwrap would start it, with the environment its
	// --setenv options give and nothing else, but in no namespace.
	argv, env := spec.Argv, append([]string{}, spec.Env...)
	if !u.realSandbox && slices.Contains(argv, "--clearenv") {
		argv, env = unwrapSandbox(argv)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Dir, cmd.Env = spec.Dir, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, log

	u.mu.Lock()
	defer u.mu.Unlock()
	u.starts[spec.Name]++
	u.order = append(u.order, spec.Name)
	u.specs[spec.Name] = spec
	u.stdins[spec.Name] = stdin
	if _, exists := u.processes[spec.Name]; exists {
		return errors.New("unit already loaded")
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	p := &testProcess{cmd: cmd, state: unitState{Active: true}, done: make(chan struct{})}
	u.processes[spec.Name] = p
	var timer *time.Timer
	if spec.Runtime > 0 && !spec.Remain {
		timer = time.AfterFunc(spec.Runtime, func() {
			u.mu.Lock()
			defer u.mu.Unlock()
			if p.state.Active {
				if err := killTestUnit(cmd); err == nil {
					p.state.TimedOut = true
				}
			}
		})
	}
	go func() {
		err := cmd.Wait()
		u.mu.Lock()
		defer u.mu.Unlock()
		if timer != nil {
			timer.Stop()
		}
		p.state.Active = spec.Remain && err == nil
		p.state.Exited = p.state.Active
		p.state.Failed = err != nil
		p.state.ExitStatus = cmd.ProcessState.ExitCode()
		close(p.done)
	}()
	return nil
}

func (u *processUnits) state(_ context.Context, name string) (unitState, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if p := u.processes[name]; p != nil {
		return p.state, nil
	}
	return unitState{}, nil
}

func (u *processUnits) list(_ context.Context, prefix string) ([]string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var names []string
	for name := range u.processes {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	return names, nil
}

func (u *processUnits) stop(ctx context.Context, name string) error {
	u.mu.Lock()
	p := u.processes[name]
	if p == nil || !p.state.Active {
		u.mu.Unlock()
		return nil
	}
	err := killTestUnit(p.cmd)
	u.mu.Unlock()
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	select {
	case <-p.done:
		u.mu.Lock()
		p.state.Active, p.state.Exited = false, false
		u.mu.Unlock()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (u *processUnits) release(_ context.Context, name string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if p := u.processes[name]; p != nil && p.state.Active {
		return errors.New("cannot release an active unit")
	}
	delete(u.processes, name)
	return nil
}

// Deliberate duplication: internal/local/internal/testdata/machine unwraps the
// same sandbox argv. Share it if the two fake unit managers share a fixture.
// unwrapSandbox returns the command after the last "--" of a sandbox argv and
// the NAME=value pairs of its --setenv options.
func unwrapSandbox(argv []string) (command, env []string) {
	i := slices.Index(argv, "--clearenv") + 1
	for ; argv[i] == "--setenv"; i += 3 {
		env = append(env, argv[i+1]+"="+argv[i+2])
	}
	if argv[i] != "--" {
		panic(fmt.Sprintf("sandbox argv has %q where its command should start", argv[i]))
	}
	return argv[i+1:], env
}

func (u *processUnits) spec(name string) unitSpec {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.specs[name]
}

func (u *processUnits) stdin(name string) []byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.stdins[name]
}

// startOrder returns the names of the units in the order they started.
func (u *processUnits) startOrder() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.order)
}

func (u *processUnits) startCount(name string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.starts[name]
}

func TestSystemdRunArgs(t *testing.T) {
	got := systemdRunArgs(unitSpec{
		Name:    "seter-attempt-a",
		Slice:   "seter-attempt.slice",
		Dir:     "/roles/author",
		Argv:    []string{"/bin/harness", "--stream"},
		Env:     []string{"PATH=/bin"},
		Stdin:   "/reports/stdin",
		Stdout:  "/reports/stream",
		Stderr:  "/reports/log",
		Limits:  UnitLimits{CPUQuota: "400%", MemoryMax: "16G", TasksMax: 8192},
		Runtime: 200 * time.Millisecond,
	})
	want := []string{
		"--user",
		"--quiet",
		"--unit=seter-attempt-a",
		"--slice=seter-attempt.slice",
		"--working-directory=/roles/author",
		"-p",
		"CPUQuota=400%",
		"-p",
		"MemoryMax=16G",
		"-p",
		"TasksMax=8192",
		"-p",
		"RuntimeMaxSec=0.2",
		"-p",
		"KillMode=control-group",
		"-p",
		"Delegate=yes",
		"-p",
		"StandardInput=file:/reports/stdin",
		"-p",
		"StandardOutput=truncate:/reports/stream",
		"-p",
		"StandardError=append:/reports/log",
		"--setenv=PATH=/bin",
		"--",
		"/bin/harness",
		"--stream",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("systemd argv = %q, want %q", got, want)
	}
}

func TestSystemdRunArgsForHost(t *testing.T) {
	// Reject a unit that loses the check limits, leaks manager variables, or
	// prevents a host tool from using a setuid helper to map subordinate IDs.
	got := systemdRunArgs(unitSpec{
		Name:    "seter-host-a",
		Slice:   "seter-host.slice",
		Dir:     "/work/wi-1/src",
		Argv:    []string{"/tools/env", "-i", "PATH=/shell/bin:/host/bin", "build"},
		Stdin:   os.DevNull,
		Stdout:  "/reports/host.out",
		Stderr:  "/reports/host.err",
		Limits:  UnitLimits{CPUQuota: "200%", MemoryMax: "4G", TasksMax: 1024},
		Runtime: time.Minute,
	})
	sandboxing := []string{
		"NoNewPrivileges",
		"PrivateUsers",
		"PrivateTmp",
		"ProtectSystem",
		"ProtectHome",
		"PrivateNetwork",
		"PrivateMounts",
		"PrivateDevices",
		"SystemCallFilter",
		"RestrictNamespaces",
		"RestrictSUIDSGID",
	}
	for i, arg := range got {
		if arg == "--" {
			break
		}
		if arg == "-p" {
			prop, _, _ := strings.Cut(got[i+1], "=")
			if slices.Contains(sandboxing, prop) {
				t.Errorf("host unit sets sandboxing property %s", prop)
			}
		}
	}
	want := []string{
		"--user",
		"--quiet",
		"--unit=seter-host-a",
		"--slice=seter-host.slice",
		"--working-directory=/work/wi-1/src",
		"-p",
		"CPUQuota=200%",
		"-p",
		"MemoryMax=4G",
		"-p",
		"TasksMax=1024",
		"-p",
		"RuntimeMaxSec=60",
		"-p",
		"KillMode=control-group",
		"-p",
		"Delegate=yes",
		"-p",
		"StandardInput=file:/dev/null",
		"-p",
		"StandardOutput=truncate:/reports/host.out",
		"-p",
		"StandardError=append:/reports/host.err",
		"--",
		"/tools/env",
		"-i",
		"PATH=/shell/bin:/host/bin",
		"build",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("systemd argv = %q, want %q", got, want)
	}
}

func TestSystemdRunArgsWithoutRuntime(t *testing.T) {
	for _, arg := range systemdRunArgs(unitSpec{}) {
		if strings.HasPrefix(arg, "RuntimeMaxSec=") {
			t.Fatalf("unlimited unit sets %s", arg)
		}
	}
}

func TestSystemdRunArgsForRemainingUnit(t *testing.T) {
	args := systemdRunArgs(unitSpec{Remain: true, Runtime: time.Second})
	if !slices.Contains(args, "--remain-after-exit") {
		t.Fatalf("world unit will not remain after exit: %v", args)
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "RuntimeMaxSec=") {
			t.Fatalf("the up timeout would stop the running world: %s", arg)
		}
	}
}

func TestSystemdRunArgsKeepArgvLiteral(t *testing.T) {
	// systemd expands $NAME and ${NAME} in a command's arguments unless the
	// dollar sign is doubled.
	got := systemdRunArgs(unitSpec{Argv: []string{"/bin/bwrap", "--setenv", "V", "${HOME}/$USER"}})
	want := []string{"--", "/bin/bwrap", "--setenv", "V", "$${HOME}/$$USER"}
	if tail := got[len(got)-len(want):]; !slices.Equal(tail, want) {
		t.Fatalf("command arguments = %q, want %q", tail, want)
	}
}

func TestSystemdUnitOutput(t *testing.T) {
	for out, want := range map[string]unitState{
		"Result=success\nActiveState=active\n":                 {Active: true},
		"ActiveState=active\nSubState=running\n":               {Active: true},
		"ActiveState=active\nSubState=exited\n":                {Active: true, Exited: true},
		"Result=timeout\nActiveState=failed\n":                 {TimedOut: true, Failed: true},
		"Result=exit-code\nExecMainCode=1\nExecMainStatus=1\n": {Failed: true, ExitStatus: 1},
		"Result=signal\nExecMainCode=2\nExecMainStatus=1\n":    {Failed: true, ExitStatus: -1},
		"ActiveState=inactive\n":                               {},
		"":                                                     {},
	} {
		if got := parseUnitState(out); got != want {
			t.Errorf("state for %q = %+v, want %+v", out, got, want)
		}
	}
	out := "seter-attempt-a.service loaded active running Attempt\nseter-attempt-b.service loaded failed failed Attempt\n" +
		"seter-host-a.service loaded active running Host\nseter-host.slice loaded active active Slice\n"
	got := parseUnitList(out, unitPrefix)
	if want := []string{"seter-attempt-a", "seter-attempt-b"}; !slices.Equal(got, want) {
		t.Errorf("units = %v, want %v", got, want)
	}
	if got := parseUnitList(out, hostPrefix); !slices.Equal(got, []string{"seter-host-a"}) {
		t.Errorf("host units = %v, want [seter-host-a]", got)
	}
	if got := parseUnitList("\n", unitPrefix); len(got) != 0 {
		t.Errorf("empty list returned %v", got)
	}
}
