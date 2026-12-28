package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/target"
)

func (r *Runner) prepareGate(ctx context.Context, lease *apiv1.Lease, _ prepareInput) prepareOutcome {
	if err := validateCommandIdentity(lease.GetAttemptId(), lease.GetWorkItem()); err != nil {
		return prepareOutcome{err: err}
	}
	head := lease.GetStartHead()
	if !gitdiff.IsObjectID(head) {
		return prepareOutcome{err: fmt.Errorf("start head %q is not a commit hash", head)}
	}
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	if timeout <= 0 {
		return prepareOutcome{err: errors.New("the lease carries no command timeout")}
	}
	if err := validateEnvironmentPaths(lease); err != nil {
		return prepareOutcome{err: err}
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
	changed, err := r.gateChangedPaths(setup, lease.GetGateBase(), head)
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
			return r.gateError(ctx, lease, "", "", nix)
		case env.ID != "":
			return r.gateError(ctx, lease, env.ID, "", outcome.err)
		default:
			return outcome
		}
	}
	return r.runHeadGate(ctx, lease, env, changed)
}

func (r *Runner) gateChangedPaths(ctx context.Context, base, head string) ([]string, error) {
	if base == "" {
		// A standalone gate lease without a PR compares to the default branch.
		base = "HEAD"
	} else if !gitdiff.IsObjectID(base) {
		return nil, fmt.Errorf("gate base %q is not a commit hash", base)
	}
	gitDir := r.layout.mirror()
	mergeBase, err := runGit(ctx, "--git-dir", gitDir, "merge-base", base, head)
	if err != nil {
		return nil, fmt.Errorf("resolve gate merge base: %w", err)
	}
	return gatePaths(ctx, []string{"--git-dir", gitDir}, mergeBase, head)
}

// gatePaths preserves Git's path bytes until it can check that they can be
// represented unchanged in the gate's JSON input.
func gatePaths(ctx context.Context, git []string, base, head string) ([]string, error) {
	changed, err := gitdiff.Paths(func(args ...string) ([]byte, error) {
		return runGitRawInput(ctx, nil, nil, append(slices.Clone(git), args...)...)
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
		return r.gateError(ctx, lease, env.ID, "", err)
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
		return r.gateError(ctx, lease, env.ID, commandLogTail(spec.Stderr), err)
	}
	evidence := filepath.Join(r.layout.reportsDir(lease.GetWorkItem(), lease.GetAttemptId()), "evidence")
	// A restarted lease reruns the command with its own empty evidence folder.
	if err := r.layout.remove(evidence); err != nil {
		return r.gateError(ctx, lease, env.ID, "", err)
	}
	if err := os.MkdirAll(evidence, 0o700); err != nil {
		return r.gateError(ctx, lease, env.ID, "", err)
	}
	input, err := json.Marshal(target.GateInput{Changed: changed, Evidence: evidence})
	if err != nil {
		return r.gateError(ctx, lease, env.ID, "", err)
	}
	op := leasedGateOperation(gateOperation, lease.GetRunGate())
	var state unitState
	state, spec, err = r.runOperation(ctx, lease, op, checkout, env, input, commandOptions{output: evidence})
	if err != nil {
		return r.gateError(ctx, lease, env.ID, commandLogTail(spec.Stderr), err)
	}
	report, err := r.readCheckReport(ctx, lease, state, spec.Stdout, lease.GetStartHead(), target.MaxGateReportBytes)
	if err != nil {
		return r.gateError(ctx, lease, env.ID, commandLogTail(spec.Stderr), err)
	}
	data, err := json.Marshal(report)
	if err != nil {
		return r.gateError(ctx, lease, env.ID, "", err)
	}
	status := "fail"
	if report.Passed {
		status = "pass"
	}
	return prepareOutcome{step: &apiv1.GateResult{Status: status, Environment: env.ID, Report: data}}
}

func (r *Runner) gateError(ctx context.Context, lease *apiv1.Lease, environment, log string, err error) prepareOutcome {
	var stop *commandStopError
	if ctx.Err() != nil || errors.As(err, &stop) {
		return prepareOutcome{err: err}
	}
	diagnostic := r.stableCommandDiagnostic(log + "\n" + err.Error())
	id := lease.GetAttemptId()
	// Match the whole runtime path before the host unit name it contains.
	diagnostic = strings.NewReplacer(
		r.layout.reportsDir(lease.GetWorkItem(), id), "<reports>",
		r.layout.hostRuntime(hostPrefix+id), "<runtime>",
		hostPrefix+id, hostPrefix+"<attempt>",
		checkPrefix+id, checkPrefix+"<attempt>",
		fetchPrefix+id, fetchPrefix+"<attempt>",
		lease.GetStartHead(), "<head>",
	).Replace(diagnostic)
	return prepareOutcome{step: &apiv1.GateResult{
		Status: "error", Environment: environment,
		Error: target.RenderError(gateOperation, diagnostic),
	}}
}
