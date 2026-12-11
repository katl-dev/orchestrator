package runner

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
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
	list(context.Context) ([]string, error)
	stop(context.Context, string) error
	release(context.Context, string) error
}

type unitSpec struct {
	Name, Slice, Dir      string
	Argv, Env             []string
	Stdin, Stdout, Stderr string
	Limits                UnitLimits
	Runtime               time.Duration
	Needs                 agent.SandboxNeeds
}

type unitState struct {
	Active, TimedOut, Failed bool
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
		"-p", "RuntimeMaxSec=" + strconv.FormatFloat(u.Runtime.Seconds(), 'f', -1, 64),
		// katl-dev-run runs rootless Podman in delegated scopes. Attempts on katl may need the same.
		"-p", "Delegate=yes",
		"-p", "StandardInput=file:" + u.Stdin,
		"-p", "StandardOutput=truncate:" + u.Stdout,
		"-p", "StandardError=append:" + u.Stderr,
	}
	// A sandboxed unit clears its environment with bwrap and carries its
	// variables in its argv, so Env is for a unit that runs outside the sandbox
	// and none sets it today.
	for _, env := range u.Env {
		args = append(args, "--setenv="+env)
	}
	args = append(args, "--")
	for _, arg := range u.Argv {
		// systemd expands $NAME and ${NAME} in a command's arguments, and
		// "$$" stands for a literal dollar sign. The sandbox's --setenv values
		// and the harness's arguments must reach the command unchanged.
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
	out, err := unitCommand(ctx, "show", "-p", "ActiveState,Result", name+".service")
	return parseUnitState(out), err
}

func (systemdUnits) list(ctx context.Context) ([]string, error) {
	out, err := systemdCommand(ctx, "systemctl", "--user", "list-units", "--all", "--plain", "--no-legend", unitPrefix+"*.service")
	return parseUnitList(out), err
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
	for line := range strings.Lines(out) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "ActiveState":
			switch value {
			case "active", "activating", "deactivating", "reloading":
				state.Active = true
			}
		case "Result":
			state.TimedOut = value == "timeout"
			state.Failed = value != "" && value != "success"
		}
	}
	return state
}

func parseUnitList(out string) []string {
	var names []string
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		name, ok := strings.CutSuffix(fields[0], ".service")
		if ok && strings.HasPrefix(name, unitPrefix) {
			names = append(names, name)
		}
	}
	return names
}
