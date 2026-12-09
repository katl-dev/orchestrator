package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
)

type processUnits struct {
	mu        sync.Mutex
	processes map[string]*testProcess
	starts    map[string]int
}

type testProcess struct {
	cmd   *exec.Cmd
	state unitState
	done  chan struct{}
}

func newProcessUnits(t *testing.T) *processUnits {
	t.Helper()
	u := &processUnits{processes: make(map[string]*testProcess), starts: make(map[string]int)}
	t.Cleanup(func() {
		names, _ := u.list(context.Background())
		for _, name := range names {
			if err := u.stop(context.Background(), name); err != nil {
				t.Error(err)
			}
		}
	})
	return u
}

func (u *processUnits) start(_ context.Context, spec unitSpec) error {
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
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Dir, cmd.Env = spec.Dir, append([]string{}, spec.Env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, log

	u.mu.Lock()
	defer u.mu.Unlock()
	u.starts[spec.Name]++
	if _, exists := u.processes[spec.Name]; exists {
		return errors.New("unit already loaded")
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	p := &testProcess{cmd: cmd, state: unitState{Active: true}, done: make(chan struct{})}
	u.processes[spec.Name] = p
	timer := time.AfterFunc(spec.Runtime, func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if p.state.Active {
			if err := killTestUnit(cmd); err == nil {
				p.state.TimedOut = true
			}
		}
	})
	go func() {
		err := cmd.Wait()
		u.mu.Lock()
		defer u.mu.Unlock()
		timer.Stop()
		p.state.Active = false
		p.state.Failed = err != nil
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

func (u *processUnits) list(context.Context) ([]string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var names []string
	for name := range u.processes {
		names = append(names, name)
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

func (u *processUnits) startCount(name string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.starts[name]
}

func TestSystemdRunArgs(t *testing.T) {
	got := systemdRunArgs(unitSpec{
		Name: "seter-attempt-a", Dir: "/roles/author", Argv: []string{"/bin/harness", "--stream"},
		Env: []string{"PATH=/bin"}, Stdin: "/reports/stdin", Stdout: "/reports/stream", Stderr: "/reports/log",
		Limits: UnitLimits{CPUQuota: "400%", MemoryMax: "16G", TasksMax: 8192}, Runtime: 200 * time.Millisecond,
	})
	want := []string{
		"--user", "--quiet", "--unit=seter-attempt-a", "--slice=seter-attempt.slice", "--working-directory=/roles/author",
		"-p", "CPUQuota=400%", "-p", "MemoryMax=16G", "-p", "TasksMax=8192", "-p", "RuntimeMaxSec=0.2", "-p", "Delegate=yes",
		"-p", "StandardInput=file:/reports/stdin", "-p", "StandardOutput=truncate:/reports/stream", "-p", "StandardError=append:/reports/log",
		"--setenv=PATH=/bin", "--", "/bin/harness", "--stream",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("systemd argv = %q, want %q", got, want)
	}
}

func TestSystemdUnitOutput(t *testing.T) {
	for out, want := range map[string]unitState{
		"Result=success\nActiveState=active\n": {Active: true},
		"Result=timeout\nActiveState=failed\n": {TimedOut: true, Failed: true},
		"ActiveState=inactive\n":               {},
		"":                                     {},
	} {
		if got := parseUnitState(out); got != want {
			t.Errorf("state for %q = %+v, want %+v", out, got, want)
		}
	}
	got := parseUnitList("seter-attempt-a.service loaded active running Attempt\nseter-attempt-b.service loaded failed failed Attempt\n")
	if want := []string{"seter-attempt-a", "seter-attempt-b"}; !slices.Equal(got, want) {
		t.Errorf("units = %v, want %v", got, want)
	}
	if got := parseUnitList("\n"); len(got) != 0 {
		t.Errorf("empty list returned %v", got)
	}
}
