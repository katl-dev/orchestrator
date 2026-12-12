package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

// prepared holds what an attempt's unit is started from.
type prepared struct {
	harness        agent.Harness
	harnessName    string
	model          string
	role           *roles.Template
	launch         agent.Launch
	launchDir      string
	worktree       string
	env            sandbox.Env
	harnessClosure []string
}

// prepareOutcome is how the preparing step of an attempt ended.
type prepareOutcome struct {
	prepared *prepared
	err      error
	// defaultBranch is set with an *envError whose commit the default branch holds.
	defaultBranch bool
	// tree is the tree of that commit.
	tree string
}

// prepare starts the attempt's Prepare step, which holds one build slot. It
// runs with mu held. The step finishes by starting what is waiting again, so
// the slot is free before the attempt waits for its own.
func (r *Runner) prepare(ctx context.Context, a *attempt) {
	a.preparing = true
	r.held["build"]++
	r.running.Go(func() {
		outcome := r.prepareAttempt(ctx, a.lease)

		r.mu.Lock()
		defer r.mu.Unlock()
		r.held["build"]--
		a.preparing = false
		// An attempt interrupted by shutdown is prepared again after a restart.
		if ctx.Err() == nil && a.phase == waiting && r.attempts[a.lease.GetAttemptId()] == a {
			err := r.finishPrepare(a, outcome)
			if err == nil {
				err = r.startWaiting(ctx)
			}
			if err != nil {
				select {
				case r.failures <- fmt.Errorf("prepare attempt %s: %w", a.lease.GetAttemptId(), err):
				default:
				}
			}
		}
	})
}

// finishPrepare runs with mu held.
func (r *Runner) finishPrepare(a *attempt, outcome prepareOutcome) error {
	if outcome.err == nil {
		a.prepared = outcome.prepared
		return nil
	}
	// Every failure leaves its cause in the attempt log, which the upload
	// cursor sends to the control plane.
	var envErr *envError
	isEnv := errors.As(outcome.err, &envErr)
	log := "prepare failed: " + outcome.err.Error() + "\n"
	if isEnv {
		log = envErr.log + "\n"
	}
	// A lease whose identity cannot name a report directory has no log to
	// write or upload, and still ends as a failure.
	if a.reportable() {
		files := r.layout.reports(a.lease.GetWorkItem(), a.lease.GetAttemptId())
		if err := os.MkdirAll(filepath.Dir(files.log), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(files.log, []byte(log), 0o600); err != nil {
			return err
		}
		a.logTotal = int64(len(log))
	}
	if !isEnv {
		return r.finishAttempt(a, measures.OutcomeFailed)
	}
	if outcome.defaultBranch {
		// The target's shell is broken, not the work: no attempt ran, and the
		// control plane counts this against no limit. The hold reports it on
		// every sync until a recheck realises the default branch's shell.
		r.hold, r.target = &envHold{
			envSettings: envSettings{
				shell:   a.lease.GetEnvironment().GetShell(),
				timeout: time.Duration(a.lease.GetCommandTimeoutMillis()) * time.Millisecond,
				commit:  a.lease.GetConfigCommit(),
			},
			tree: outcome.tree, log: envErr.log,
		}, nil
		return r.endAttempt(a, &apiv1.AttemptResult{
			Outcome: string(measures.OutcomeStopped), UsageSequence: 1, EnvironmentError: envErr.log,
		})
	}
	return r.finishAttempt(a, measures.OutcomeFailed)
}

// prepareAttempt makes the work item's worktree, realises the shell of the
// start head and finds what the harness needs from the store. It runs outside mu.
func (r *Runner) prepareAttempt(ctx context.Context, lease *apiv1.Lease) prepareOutcome {
	p, err := r.prepareLaunch(lease)
	if err != nil {
		return prepareOutcome{err: err}
	}
	// A scratch folder left by an interrupted start holds nothing the next
	// unit may see. Release it here so an in-place fallback runs outside mu.
	if err := r.layout.remove(r.layout.scratchDir(lease.GetWorkItem(), lease.GetAttemptId())); err != nil {
		return prepareOutcome{err: err}
	}
	// A log left by an interrupted run of this step is not this run's. Nothing
	// uploads a waiting attempt's log, so removing it makes the step safe to repeat.
	if err := os.Remove(r.layout.reports(lease.GetWorkItem(), lease.GetAttemptId()).log); err != nil && !errors.Is(err, os.ErrNotExist) {
		return prepareOutcome{err: err}
	}
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	if timeout <= 0 {
		return prepareOutcome{err: errors.New("the lease carries no command timeout")}
	}
	commit := lease.GetStartHead()
	setup, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if !commitPattern.MatchString(commit) {
		return prepareOutcome{err: fmt.Errorf("start head %q is not a commit hash", commit)}
	}
	if err := r.layout.ensureMirror(setup, r.cfg.Remote); err != nil {
		return prepareOutcome{err: err}
	}
	if p.worktree, err = r.layout.ensureWorktree(setup, lease.GetWorkItem(), commit); err != nil {
		return prepareOutcome{err: err}
	}
	tree, err := r.commitTree(setup, commit)
	if err != nil {
		return prepareOutcome{err: err}
	}
	p.env, err = r.realise(ctx, tree, lease.GetEnvironment().GetShell(), timeout)
	if err != nil {
		var envErr *envError
		if !errors.As(err, &envErr) {
			return prepareOutcome{err: err}
		}
		// A timed-out realisation still needs to classify the failure by ancestry.
		ancestry, cancelAncestry := context.WithTimeout(ctx, timeout)
		defer cancelAncestry()
		onDefault, checkErr := r.isDefaultBranchCommit(ancestry, commit)
		if checkErr != nil {
			return prepareOutcome{err: checkErr}
		}
		return prepareOutcome{err: err, defaultBranch: onDefault, tree: tree}
	}
	// Seeding has its own bound so the closure lookup keeps its full timeout.
	seed, cancelSeed := context.WithTimeout(ctx, timeout)
	err = r.layout.seedCache(seed, lease.GetWorkItem(), p.env.ID)
	cancelSeed()
	if err != nil {
		return prepareOutcome{err: err}
	}
	// The harness comes from the runner's own closure, never from the commit's.
	if root := sandbox.StoreRoot(p.launch.Argv[0]); root != "" {
		inspect, cancelInspect := context.WithTimeout(ctx, timeout)
		defer cancelInspect()
		if p.harnessClosure, err = r.closure(inspect, nil, root); err != nil {
			return prepareOutcome{err: err}
		}
	}
	return prepareOutcome{prepared: p}
}

// prepareLaunch validates the lease and asks the adapter for the launch.
func (r *Runner) prepareLaunch(lease *apiv1.Lease) (*prepared, error) {
	id, item, role := lease.GetAttemptId(), lease.GetWorkItem(), lease.GetRole()
	profile, harness, model, err := r.attemptHarness(lease)
	if err != nil {
		return nil, err
	}
	if !attemptIDPattern.MatchString(id) || !pathComponent(item) ||
		!pathComponent(profile.Harness) || !pathComponent(role) {
		return nil, fmt.Errorf("lease %q has an invalid identity", id)
	}
	tmpl, err := roles.Load(role)
	if err != nil {
		return nil, err
	}
	dir := r.layout.roleDir(profile.Harness, role)
	// The directory is shared by attempts of this harness and role.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	launch, err := harness.Prepare(agent.Spec{
		Profile: profile, ModelID: model, Brief: lease.GetBrief(), LaunchDir: dir, LaunchPath: sandboxlayout.LaunchDir,
		Dirs:   []agent.Dir{{Path: sandboxlayout.WorkDir, Access: tmpl.Access}, {Path: sandboxlayout.OutDir, Access: agent.Write}},
		Access: tmpl.Access, ResultSchema: []byte(`{"type":"object"}`),
	})
	if err != nil {
		return nil, err
	}
	if len(launch.Argv) == 0 {
		return nil, errors.New("the adapter returned no command")
	}
	return &prepared{
		harness: harness, harnessName: profile.Harness, model: model, role: tmpl,
		launch: launch, launchDir: dir,
	}, nil
}

// reload realises the shell of the tree that the worktree would commit, for the
// reload after a turn. A tree that equals the last one evaluated calls no Nix.
// The caller holds the build slot.
func (r *Runner) reload(ctx context.Context, lease *apiv1.Lease, worktree string) (sandbox.Env, error) {
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	if timeout <= 0 {
		return sandbox.Env{}, errors.New("the lease carries no command timeout")
	}
	setup, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tree, err := r.worktreeTree(setup, worktree)
	if err != nil {
		return sandbox.Env{}, err
	}
	return r.realise(ctx, tree, lease.GetEnvironment().GetShell(), timeout)
}

// commandUnit describes the unit of one target command in the Fetch or Check
// profile, run in env with the work item's worktree and cache writable. The
// caller creates the scratch folder the box names and removes it when the unit ends.
func (r *Runner) commandUnit(lease *apiv1.Lease, profile sandbox.Profile, args []string, env sandbox.Env) (unitSpec, error) {
	var prefix, slice string
	switch profile {
	case sandbox.Fetch:
		prefix, slice = fetchPrefix, fetchSlice
	case sandbox.Check:
		prefix, slice = checkPrefix, checkSlice
	default:
		return unitSpec{}, fmt.Errorf("profile %q is not a command profile", profile)
	}
	id, item := lease.GetAttemptId(), lease.GetWorkItem()
	if err := validateCommandIdentity(id, item); err != nil {
		return unitSpec{}, err
	}
	box := sandbox.Box{
		Env: env, Tools: r.cfg.Sandbox, Profile: profile,
		Work: r.layout.worktree(item), WorkWrite: true,
		Cache: r.layout.cacheDir(item), Scratch: r.layout.scratchDir(item, string(profile)+"-"+id), Etc: r.layout.etcDir(),
		Mirror: r.layout.mirror(), CacheVariable: lease.GetEnvironment().GetCacheVariable(),
	}
	argv, err := box.Argv(args)
	if err != nil {
		return unitSpec{}, err
	}
	reports := r.layout.reportsDir(item, id)
	return unitSpec{
		Name: prefix + id, Slice: slice, Dir: box.Work, Argv: argv, Stdin: os.DevNull,
		Stdout: filepath.Join(reports, string(profile)+".out"), Stderr: filepath.Join(reports, string(profile)+".err"),
		Limits: r.cfg.Limits, Runtime: time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond,
	}, nil
}

// hostUnit describes a target command in the host's namespaces. The caller
// supplies the selected operation's timeout and path to its standard input.
func (r *Runner) hostUnit(lease *apiv1.Lease, args []string, env sandbox.Env, trusted bool, stdin string, timeout time.Duration) (unitSpec, error) {
	id, item := lease.GetAttemptId(), lease.GetWorkItem()
	if err := validateCommandIdentity(id, item); err != nil {
		return unitSpec{}, err
	}
	if r.layout.runtimeRoot == "" {
		return unitSpec{}, errors.New("XDG_RUNTIME_DIR is required for a host unit")
	}
	account, err := r.currentUser()
	if err != nil {
		return unitSpec{}, fmt.Errorf("look up runner user: %w", err)
	}
	name := hostPrefix + id
	dir, home, cache := r.layout.worktree(item), r.layout.homeDir(item), r.layout.cacheDir(item)
	if trusted {
		dir, home, cache = r.layout.trustedMain(), r.layout.trustedHome(), r.layout.sharedCache(env.ID)
	}
	host := sandbox.Host{
		Env: env, EnvBin: r.cfg.Sandbox.Env, CABundle: r.cfg.Sandbox.CABundle,
		Home: home, Runtime: r.layout.hostRuntime(name), User: account.Username,
		Cache: cache, CacheVariable: lease.GetEnvironment().GetCacheVariable(), Path: r.cfg.HostPath,
	}
	argv, err := host.Argv(args)
	if err != nil {
		return unitSpec{}, err
	}
	// An existing home belongs to the same work item or trusted checkout.
	if err := os.MkdirAll(home, 0o700); err != nil {
		return unitSpec{}, err
	}
	// A retry of this unit uses the same runtime directory.
	if err := os.MkdirAll(host.Runtime, 0o700); err != nil {
		return unitSpec{}, err
	}
	reports := r.layout.reportsDir(item, id)
	return unitSpec{
		Name: name, Slice: hostSlice, Dir: dir, Argv: argv, Stdin: stdin,
		Stdout: filepath.Join(reports, "host.out"), Stderr: filepath.Join(reports, "host.err"),
		Limits: r.cfg.Limits, Runtime: timeout,
	}, nil
}

func validateCommandIdentity(id, item string) error {
	if !attemptIDPattern.MatchString(id) || !pathComponent(item) {
		return fmt.Errorf("lease %q has an invalid identity", id)
	}
	return nil
}
