package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
	"unicode/utf8"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/target"
)

func (r *Runner) prepareGate(ctx context.Context, lease *apiv1.Lease) prepareOutcome {
	if err := validateCommandIdentity(lease.GetAttemptId(), lease.GetWorkItem()); err != nil {
		return prepareOutcome{err: err}
	}
	head := lease.GetStartHead()
	if !commitPattern.MatchString(head) {
		return prepareOutcome{err: fmt.Errorf("start head %q is not a commit hash", head)}
	}
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	if timeout <= 0 {
		return prepareOutcome{err: errors.New("the lease carries no command timeout")}
	}
	setup, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := r.layout.ensureMirror(setup, r.cfg.Remote); err != nil {
		return prepareOutcome{err: err}
	}
	tree, err := r.commitTree(setup, head)
	if err != nil {
		return prepareOutcome{err: err}
	}
	changed, err := r.gateChangedPaths(setup, head)
	if err != nil {
		return prepareOutcome{err: err}
	}
	cancel()

	env, outcome := r.prepareEnvironment(ctx, lease, head, tree, timeout, false)
	if outcome.err != nil {
		var nix *envError
		switch {
		case outcome.defaultBranch:
			return outcome
		case errors.As(outcome.err, &nix):
			return gateError(ctx, "", "", nix)
		case env.ID != "":
			return gateError(ctx, env.ID, "", outcome.err)
		default:
			return outcome
		}
	}
	return r.runHeadGate(ctx, lease, env, changed)
}

func (r *Runner) gateChangedPaths(ctx context.Context, head string) ([]string, error) {
	gitDir := r.layout.mirror()
	base, err := runGit(ctx, "--git-dir", gitDir, "merge-base", "HEAD", head)
	if err != nil {
		return nil, fmt.Errorf("resolve gate merge base: %w", err)
	}
	changed, err := gitdiff.Paths(func(args ...string) ([]byte, error) {
		return runGitRawInput(ctx, nil, nil, append([]string{"--git-dir", gitDir}, args...)...)
	}, base, head)
	if err != nil {
		return nil, fmt.Errorf("read gate changed paths: %w", err)
	}
	for _, path := range changed {
		if !utf8.ValidString(path) {
			return nil, fmt.Errorf("gate changed path %q is not UTF-8", path)
		}
	}
	if changed == nil {
		// Encode an empty list of paths as a JSON array.
		return []string{}, nil
	}
	return changed, nil
}

const gateOperation = "gate"

func (r *Runner) runHeadGate(ctx context.Context, lease *apiv1.Lease, env sandbox.Env, changed []string) prepareOutcome {
	checkout, cleanup, err := r.checkWorktree(ctx, lease, lease.GetStartHead())
	if err != nil {
		return gateError(ctx, env.ID, "", err)
	}
	defer func() {
		var stop *commandStopError
		if !errors.As(err, &stop) {
			cleanup()
		}
	}()
	var spec unitSpec
	spec, err = r.fetchCheckDependencies(ctx, lease, gateOperation, env, checkout, lease.GetStartHead())
	if err != nil {
		return gateError(ctx, env.ID, commandLogTail(spec.Stderr), err)
	}
	evidence := filepath.Join(r.layout.reportsDir(lease.GetWorkItem(), lease.GetAttemptId()), "evidence")
	// A restarted lease reruns the command with its own empty evidence folder.
	if err := r.layout.remove(evidence); err != nil {
		return gateError(ctx, env.ID, "", err)
	}
	if err := os.MkdirAll(evidence, 0o700); err != nil {
		return gateError(ctx, env.ID, "", err)
	}
	input, err := json.Marshal(target.GateInput{Changed: changed, Evidence: evidence})
	if err != nil {
		return gateError(ctx, env.ID, "", err)
	}
	gate := lease.GetRunGate()
	timeout := time.Duration(gate.GetTimeoutNanos())
	if timeout == 0 {
		timeout = time.Duration(gate.GetTimeoutMillis()) * time.Millisecond
	}
	options := commandOptions{
		timeout: timeout,
		output:  evidence,
		devices: operationDevices(lease.GetEnvironment().GetPaths(), gate.GetRequires(), gate.GetCommand().GetHost()),
	}
	var state unitState
	state, spec, err = r.runOperation(ctx, lease, gateOperation, gate.GetCommand(), input, env, checkout, options)
	if err == nil && state.TimedOut {
		err = errors.New("command timed out")
	}
	if err != nil {
		return gateError(ctx, env.ID, commandLogTail(spec.Stderr), err)
	}
	report, err := r.readCheckReport(ctx, lease, state, spec.Stdout, lease.GetStartHead(), target.MaxGateReportBytes)
	if err != nil {
		return gateError(ctx, env.ID, commandLogTail(spec.Stderr), err)
	}
	data, err := json.Marshal(report)
	if err != nil {
		return gateError(ctx, env.ID, "", err)
	}
	status := "fail"
	if report.Passed {
		status = "pass"
	}
	return prepareOutcome{gate: &apiv1.GateResult{Status: status, Environment: env.ID, Report: data}}
}

func gateError(ctx context.Context, environment, log string, err error) prepareOutcome {
	var stop *commandStopError
	if ctx.Err() != nil || errors.As(err, &stop) {
		return prepareOutcome{err: err}
	}
	return prepareOutcome{gate: &apiv1.GateResult{
		Status: "error", Environment: environment,
		Error: target.RenderError(gateOperation, log+"\n"+err.Error()),
	}}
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

// runOperation runs a target operation against the caller's checkout and
// records its command result in either execution mode.
func (r *Runner) runOperation(ctx context.Context, lease *apiv1.Lease, op string, command *apiv1.Command, input []byte, env sandbox.Env, checkout string, options commandOptions) (unitState, unitSpec, error) {
	if options.timeout <= 0 {
		return unitState{}, unitSpec{}, fmt.Errorf("%s has no command timeout", op)
	}
	if !command.GetHost() {
		return r.runSandboxCommand(ctx, lease, sandbox.Check, op, command.GetArgs(), input, env, checkout, options)
	}
	if err := ctx.Err(); err != nil {
		return unitState{}, unitSpec{}, err
	}
	spec, err := r.hostUnit(lease, command.GetArgs(), env, false, "", options.timeout)
	if err != nil {
		return unitState{}, unitSpec{}, err
	}
	defer func() {
		var stop *commandStopError
		if !errors.As(err, &stop) {
			r.layout.cleanup(r.layout.hostRuntime(spec.Name))
		}
	}()
	spec.Dir = checkout
	if err = r.commandFiles(lease, op, input, &spec); err != nil {
		return unitState{}, spec, err
	}
	state, err := r.runRecordedCommand(ctx, lease.GetAttemptId(), op, spec)
	return state, spec, err
}
