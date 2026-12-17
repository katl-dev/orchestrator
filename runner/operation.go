package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/runner/sandbox"
)

type operation struct {
	name     string
	command  *apiv1.Command
	timeout  time.Duration
	requires []string
}

func leasedGateOperation(name string, gate *apiv1.Gate) operation {
	timeout := time.Duration(gate.GetTimeoutNanos())
	if timeout == 0 {
		timeout = time.Duration(gate.GetTimeoutMillis()) * time.Millisecond
	}
	return operation{name: name, command: gate.GetCommand(), timeout: timeout, requires: gate.GetRequires()}
}

func requestFiles(folder string) (stdin, stdout, stderr string) {
	return filepath.Join(folder, "input.json"), filepath.Join(folder, "report.json"), filepath.Join(folder, "log")
}

// runOperation runs a gate or build using the leased execution policy. The
// caller owns the worktree and holds the operation's slots until it returns.
func (r *Runner) runOperation(ctx context.Context, lease *apiv1.Lease, op operation, worktree string, env sandbox.Env, input []byte, options commandOptions) (state unitState, spec unitSpec, err error) {
	if op.timeout <= 0 {
		return unitState{}, unitSpec{}, fmt.Errorf("%s has no command timeout", op.name)
	}
	if err := ctx.Err(); err != nil {
		return unitState{}, unitSpec{}, err
	}
	options.timeout = op.timeout
	if !op.command.GetHost() {
		options.devices = operationDevices(lease.GetEnvironment().GetPaths(), op.requires, false)
		return r.runSandboxCommand(ctx, lease, sandbox.Check, op.name, op.command.GetArgs(), input, env, worktree, options)
	}
	spec, err = r.hostUnit(lease, op.command.GetArgs(), env, false, "", op.timeout)
	if err != nil {
		return unitState{}, unitSpec{}, err
	}
	defer func() {
		var stop *commandStopError
		if !errors.As(err, &stop) {
			r.layout.cleanup(r.layout.hostRuntime(spec.Name))
		}
	}()
	spec.Dir = worktree
	if err = r.commandFiles(lease, op.name, input, &spec, options); err != nil {
		return unitState{}, spec, err
	}
	state, err = r.runTargetUnit(ctx, lease, op.name, spec, options)
	return state, spec, err
}

// Requests publish their outcome as an attempt event.
func (r *Runner) runTargetUnit(ctx context.Context, lease *apiv1.Lease, op string, spec unitSpec, options commandOptions) (unitState, error) {
	if options.requestDir != "" {
		return r.runCommand(ctx, spec)
	}
	return r.runRecordedCommand(ctx, lease.GetAttemptId(), op, spec)
}

func operationDevices(paths, requires []string, host bool) []string {
	if host {
		return nil
	}
	var devices []string
	for _, path := range paths {
		if slices.Contains(requires, filepath.Base(path)) {
			devices = append(devices, path)
		}
	}
	return devices
}
