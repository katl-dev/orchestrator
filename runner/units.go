package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

// UnitLimits controls resources available to one attempt.
type UnitLimits struct {
	CPUQuota, MemoryMax string
	TasksMax            int
}

type units interface {
	start(context.Context, unitSpec) error
	state(context.Context, string) (unitState, error)
	list(context.Context, string) ([]string, error)
	stop(context.Context, string) error
	release(context.Context, string) error
}

type unitSpec struct {
	Name, Slice, Dir      string
	Argv, Env             []string
	Stdin, Stdout, Stderr string
	Limits                UnitLimits
	Runtime               time.Duration
	Remain                bool
	Needs                 agent.SandboxNeeds
}

type unitState struct {
	Active, Exited, TimedOut, Failed bool
	ExitStatus                       int
}

const hostManagerTimeout = 10 * time.Second

// sweepHostUnits retries a bounded cleanup pass. A failed manager call leaves
// the named unit's state unknown, so each pass observes it before writing.
func sweepHostUnits(ctx context.Context, u units, d *diskLayout) error {
	return retrySweep(ctx, func() error { return sweepHostUnitsOnce(ctx, u, d) })
}

// sweepCommandUnits runs the same bounded pass over the units with one prefix.
func sweepCommandUnits(ctx context.Context, u units, prefix string) error {
	return retrySweep(ctx, func() error { return sweepCommandUnitsOnce(ctx, u, prefix) })
}

func retrySweep(ctx context.Context, once func() error) error {
	var err error
	for _, delay := range []time.Duration{0, 100 * time.Millisecond, 200 * time.Millisecond} {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return errors.Join(err, ctx.Err())
			case <-time.After(jitter(delay)):
			}
		}
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		if err = once(); err == nil {
			return nil
		}
	}
	return err
}

func listUnits(ctx context.Context, u units, prefix string) ([]string, error) {
	call, cancel := context.WithTimeout(ctx, hostManagerTimeout)
	defer cancel()
	names, err := u.list(call, prefix)
	if err != nil {
		return nil, fmt.Errorf("list %s units: %w", prefix, err)
	}
	return names, nil
}

func sweepCommandUnitsOnce(ctx context.Context, u units, prefix string) error {
	names, err := listUnits(ctx, u, prefix)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := releaseUnit(ctx, u, name); err != nil {
			return err
		}
	}
	return nil
}

func sweepHostUnitsOnce(ctx context.Context, u units, d *diskLayout) error {
	names, err := listUnits(ctx, u, hostPrefix)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := releaseHostUnit(ctx, u, d, name); err != nil {
			return err
		}
	}
	if d.runtimeRoot != "" {
		entries, err := os.ReadDir(d.hostRuntimes())
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("read host unit runtime directories", "path", d.hostRuntimes(), "error", err)
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), vmPrefix) && !slices.Contains(names, entry.Name()) {
				d.cleanup(d.hostRuntime(entry.Name()))
			}
		}
	}
	return nil
}

// releaseUnit stops a unit only while it is observed active, then releases it.
func releaseUnit(ctx context.Context, u units, name string) error {
	call, cancel := context.WithTimeout(ctx, hostManagerTimeout)
	state, err := u.state(call, name)
	cancel()
	if err != nil {
		return fmt.Errorf("observe unit %s: %w", name, err)
	}
	if state.Active {
		// A stop is needed only while the named unit is still active.
		call, cancel = context.WithTimeout(ctx, hostManagerTimeout)
		err = u.stop(call, name)
		cancel()
		if err != nil {
			return fmt.Errorf("stop unit %s: %w", name, err)
		}
	}
	// Releasing an already unloaded unit is a no-op.
	call, cancel = context.WithTimeout(ctx, hostManagerTimeout)
	err = u.release(call, name)
	cancel()
	if err != nil {
		return fmt.Errorf("release unit %s: %w", name, err)
	}
	return nil
}

func releaseHostUnit(ctx context.Context, u units, d *diskLayout, name string) error {
	if err := releaseUnit(ctx, u, name); err != nil {
		return err
	}
	if d.runtimeRoot != "" {
		d.cleanup(d.hostRuntime(name))
	}
	return nil
}

// Each kind of unit has one name prefix and one slice ([Where attempts run]
// in docs/design/runner.md).
const (
	unitPrefix   = "seter-attempt-"
	attemptSlice = "seter-attempt.slice"
	fetchPrefix  = "seter-fetch-"
	fetchSlice   = "seter-fetch.slice"
	checkPrefix  = "seter-check-"
	checkSlice   = "seter-check.slice"
	hostPrefix   = "seter-host-"
	hostSlice    = "seter-host.slice"
	vmPrefix     = "seter-vm-"
	vmSlice      = "seter-vm.slice"
)

var attemptIDPattern = regexp.MustCompile("^[0-9A-Za-z-]+$")

type systemdUnits struct{}

var _ units = systemdUnits{}

func systemdRunArgs(u unitSpec) []string {
	args := []string{
		"--user", "--quiet", "--unit=" + u.Name, "--slice=" + u.Slice, "--working-directory=" + u.Dir,
		"-p", "CPUQuota=" + u.Limits.CPUQuota,
		"-p", "MemoryMax=" + u.Limits.MemoryMax,
		"-p", "TasksMax=" + strconv.Itoa(u.Limits.TasksMax),
	}
	if u.Remain {
		args = append(args, "--remain-after-exit")
	} else if u.Runtime != 0 {
		limit := strconv.FormatFloat(u.Runtime.Seconds(), 'f', -1, 64)
		if u.Runtime%time.Microsecond > 0 {
			// Round to systemd's timer resolution so a positive runtime
			// below one microsecond still sets a positive limit.
			limit = strconv.FormatInt(u.Runtime.Microseconds()+1, 10) + "us"
		}
		args = append(args, "-p", "RuntimeMaxSec="+limit)
	}
	args = append(args,
		"-p", "KillMode=control-group",
		// katl-dev-run runs rootless Podman in delegated scopes. Attempts on katl may need the same.
		"-p", "Delegate=yes",
		"-p", "StandardInput=file:"+u.Stdin,
		"-p", "StandardOutput=truncate:"+u.Stdout,
		"-p", "StandardError=append:"+u.Stderr,
	)
	// Sandboxed and host commands clear their environment and carry their
	// variables in argv.
	for _, env := range u.Env {
		args = append(args, "--setenv="+env)
	}
	args = append(args, "--")
	for _, arg := range u.Argv {
		// systemd expands $NAME and ${NAME} in arguments. Double each dollar
		// sign so environment values and command arguments arrive verbatim.
		args = append(args, strings.ReplaceAll(arg, "$", "$$"))
	}
	return args
}

func (systemdUnits) start(ctx context.Context, u unitSpec) error {
	// The caller records started before this call. The fixed name identifies the unit on adoption.
	_, err := systemdCommand(ctx, "systemd-run", systemdRunArgs(u)...)
	return err
}

func (systemdUnits) state(ctx context.Context, name string) (unitState, error) {
	out, err := unitCommand(ctx, "show", "-p", "ActiveState,SubState,Result,ExecMainCode,ExecMainStatus", name+".service")
	return parseUnitState(out), err
}

func (systemdUnits) list(ctx context.Context, prefix string) ([]string, error) {
	out, err := systemdCommand(ctx, "systemctl", "--user", "list-units", "--all", "--plain", "--no-legend", prefix+"*.service")
	return parseUnitList(out, prefix), err
}

func (systemdUnits) stop(ctx context.Context, name string) error {
	_, err := unitCommand(ctx, "stop", name+".service")
	return err
}

func (systemdUnits) release(ctx context.Context, name string) error {
	_, err := unitCommand(ctx, "reset-failed", name+".service")
	return err
}

func systemdCommand(ctx context.Context, command string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w: %s", command, args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func unitCommand(ctx context.Context, args ...string) (string, error) {
	out, err := systemdCommand(ctx, "systemctl", append([]string{"--user"}, args...)...)
	if err != nil && ctx.Err() == nil && (strings.Contains(out, "not loaded") || strings.Contains(out, "could not be found")) {
		return "", nil
	}
	return out, err
}

func parseUnitState(out string) unitState {
	var state unitState
	var code string
	for line := range strings.Lines(out) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "ActiveState":
			switch value {
			case "active", "activating", "deactivating", "reloading":
				state.Active = true
			}
		case "ExecMainCode":
			code = value
		case "SubState":
			state.Exited = value == "exited"
		case "ExecMainStatus":
			state.ExitStatus, _ = strconv.Atoi(value)
		case "Result":
			state.TimedOut = value == "timeout"
			state.Failed = value != "" && value != "success"
		}
	}
	if state.Failed && code != "" && code != "1" {
		// ExecMainStatus is a signal number when the command did not exit.
		state.ExitStatus = -1
	}
	return state
}

// runCommand holds the caller's slot until the command has exited.
// Deliberate duplication: probeUsage in probe.go polls its own unit to service
// the stdin hold. Share the loop if target commands need that hold.
func (r *Runner) runCommand(ctx context.Context, spec unitSpec) (state unitState, err error) {
	if err := ctx.Err(); err != nil {
		return unitState{}, err
	}
	wait := spec.Runtime + 5*time.Second
	if spec.Remain {
		// A remaining unit has no systemd runtime limit. Only the wait
		// for its main command is bounded here.
		wait = spec.Runtime
	}
	call, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	exited := false
	keep := false
	defer func() {
		if spec.Remain && !exited && !keep && ctx.Err() == nil && errors.Is(call.Err(), context.DeadlineExceeded) {
			state, err = unitState{TimedOut: true, Failed: true}, nil
		}
		if keep {
			return
		}
		// A lost start response can leave the named unit running. Stopping
		// and releasing an absent unit are safe to repeat.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if !exited {
			if stopErr := r.units.stop(cleanup, spec.Name); stopErr != nil {
				// The manager may have stopped the unit despite losing its
				// response. Repeat the write only if observation shows it live.
				cleanupErr := retryObservation(cleanup, func() error {
					state, observeErr := r.units.state(cleanup, spec.Name)
					if observeErr != nil || !state.Active {
						return observeErr
					}
					return r.units.stop(cleanup, spec.Name)
				})
				if cleanupErr != nil {
					err = errors.Join(err, &commandStopError{errors.Join(stopErr, cleanupErr)})
					return
				}
			}
		}
		err = errors.Join(err, r.units.release(cleanup, spec.Name))
	}()
	if err := r.units.start(call, spec); err != nil {
		return unitState{}, err
	}
	poll := time.NewTicker(r.poll)
	defer poll.Stop()
	for {
		var state unitState
		err := retryObservation(call, func() error {
			observe, cancel := context.WithTimeout(call, hostManagerTimeout)
			defer cancel()
			var err error
			state, err = r.units.state(observe, spec.Name)
			return err
		})
		if err != nil {
			return unitState{}, err
		}
		if !state.Active {
			exited = true
			state.Failed = state.Failed || spec.Remain
			return state, nil
		}
		if spec.Remain && state.Exited && call.Err() == nil {
			keep = !state.Failed && state.ExitStatus == 0
			return state, nil
		}
		select {
		case <-call.Done():
			return unitState{}, call.Err()
		case <-poll.C:
		}
	}
}

// commandStopError means the caller cannot release a worktree for reuse.
type commandStopError struct{ error }

func parseUnitList(out, prefix string) []string {
	var names []string
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		name, ok := strings.CutSuffix(fields[0], ".service")
		if ok && strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	return names
}
