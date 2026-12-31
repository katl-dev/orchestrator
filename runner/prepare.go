package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/pathname"
	"github.com/katl-dev/orchestrator/internal/runnerclient"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/sandboxlayout"
	"github.com/katl-dev/orchestrator/target"
)

// prepared holds what an attempt's unit is started from.
type prepared struct {
	rebaseTurn     *rebaseTurn
	profile        agent.Profile
	harness        agent.Harness
	harnessName    string
	model          string
	role           *roles.Template
	launch         agent.Launch
	launchDir      string
	worktree       string
	worktreeGit    []string
	env            sandbox.Env
	harnessClosure []string
	brief          string
	inputs         map[string][]byte
	resume         *agent.Session
}

// prepareInput carries the options for a preparation step. Rebase also needs
// the live attempt to capture a model's resolution before replay continues.
type prepareInput struct {
	rebased       string
	keepLog       bool
	rebaseAttempt *attempt
}

// prepareOutcome is how the preparing step of an attempt ended.
type prepareOutcome struct {
	step  any
	err   error
	cause apitransport.TerminalCause
	// The old directory belongs to the remover, including its report paths.
	blockedWorkDir bool
	// defaultBranch is set with an *envError whose commit the default branch holds.
	defaultBranch bool
	// tree is the tree of that commit.
	tree string
}

// prepare starts the attempt's next preparation step with mu held. It
// releases the step's slots before starting what is waiting again.
func (r *Runner) prepare(ctx context.Context, a *attempt) {
	step, cancel := context.WithCancel(ctx)
	a.cancelPrepare = cancel
	slots, lease := a.prepareSlots(), proto.CloneOf(a.lease)
	input := prepareInput{rebased: a.rebased, keepLog: a.readRepair != nil, rebaseAttempt: a}
	for slot, count := range slots {
		r.held[slot] += int(count)
	}
	r.running.Go(func() {
		defer cancel()
		outcome := r.prepareAttempt(step, lease, input)

		r.mu.Lock()
		defer r.mu.Unlock()
		var stopErr *commandStopError
		uncertain := errors.As(outcome.err, &stopErr)
		if !uncertain {
			for slot, count := range slots {
				r.held[slot] -= int(count)
			}
			a.cancelPrepare = nil
		}
		// An attempt interrupted by shutdown is prepared again after a restart.
		if ctx.Err() == nil && a.phase == waiting && r.attempts[a.lease.GetAttemptId()] == a {
			var err error
			switch {
			case uncertain:
				// Adoption must sweep this command before the checkout is reused.
				err = outcome.err
			case a.stopRequested:
				err = r.finishAttempt(a, measures.OutcomeStopped)
			default:
				err = r.finishPrepare(a, outcome)
			}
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
	if kind, ok := kindOf(a.lease); ok {
		if handled, err := kind.finish(r, a, outcome); handled {
			return err
		}
	}
	if outcome.blockedWorkDir {
		slog.Warn("prepare could not release the work directory", "attempt", a.lease.GetAttemptId(), "error", outcome.err)
		return r.finishAttempt(a, measures.OutcomeFailed)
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
		flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		if a.rebaseTurn != nil {
			flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
		}
		f, err := os.OpenFile(files.log, flags, 0o600)
		if err != nil {
			return err
		}
		if a.rebaseTurn != nil {
			// Discard any diagnostic left after the durable end of the last
			// turn by an interrupted preparation failure.
			if err := f.Truncate(a.logTotal); err != nil {
				_ = f.Close()
				return err
			}
		}
		_, err = f.WriteString(log)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		a.logTotal, err = fileSize(files.log)
		if err != nil {
			return err
		}
	}
	if !isEnv {
		if outcome.cause != "" {
			return r.finishAttemptWithCause(a, measures.OutcomeFailed, outcome.cause)
		}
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
			tree: outcome.tree,
			log:  envErr.log,
		}, nil
		return r.endWithCause(a, &apiv1.AttemptResult{
			Outcome:          string(measures.OutcomeStopped),
			UsageSequence:    1,
			EnvironmentError: envErr.log,
		}, apitransport.CauseEnvironment)
	}
	return r.finishAttemptWithCause(a, measures.OutcomeFailed, apitransport.CauseEnvironment)
}

// prepareAttempt runs a preparation step outside mu.
func (r *Runner) prepareAttempt(ctx context.Context, lease *apiv1.Lease, input prepareInput) prepareOutcome {
	kind, ok := kindOf(lease)
	if !ok {
		return prepareOutcome{err: fmt.Errorf("unknown lease kind %q", lease.GetKind())}
	}
	if kind.mirrorOnly {
		return kind.prepare(r, ctx, lease, input)
	}
	// Finish any in-place release before a reopened item can write, including
	// a log from a failed role lookup. The remover serializes with the drain.
	if item := lease.GetWorkItem(); pathname.ValidComponent(item) {
		work := r.layout.workDir(item)
		if r.layout.removalPending(work) {
			if err := r.layout.remove(work); err != nil {
				return prepareOutcome{err: err, blockedWorkDir: true}
			}
			r.layout.pruneReleasedWorktrees(ctx)
		}
	}
	return kind.prepare(r, ctx, lease, input)
}

func validateEnvironmentPaths(lease *apiv1.Lease) error {
	for _, path := range lease.GetEnvironment().GetPaths() {
		if _, err := sandbox.DevicePresent(path); err != nil {
			return fmt.Errorf("configuration error: environment.paths: %w", err)
		}
	}
	return nil
}

func (r *Runner) prepareRoleLease(ctx context.Context, lease *apiv1.Lease, input prepareInput) prepareOutcome {
	p, err := r.prepareRole(lease)
	if err != nil {
		return prepareOutcome{err: err}
	}
	if err := validateEnvironmentPaths(lease); err != nil {
		return prepareOutcome{err: err}
	}
	if err := apitransport.ValidateLeaseFiles(lease.GetFiles()); err != nil {
		return prepareOutcome{err: err}
	}
	p.brief = lease.GetBrief()
	if err := r.clearTurnScratch(lease); err != nil {
		return prepareOutcome{err: err}
	}
	if p.role.Access == agent.Write {
		if err := validateDeliveryLease(lease); err != nil {
			return prepareOutcome{err: err}
		}
	} else if cause, err := r.prepareLaunch(p, p.brief, nil); err != nil {
		return prepareOutcome{err: err, cause: cause}
	}
	// A parked repair keeps the first turn's log for the existing upload cursor.
	// For an initial preparation, removing any stale log makes the step repeatable.
	if !input.keepLog {
		if err := os.Remove(r.layout.reports(lease.GetWorkItem(), lease.GetAttemptId()).log); err != nil && !errors.Is(err, os.ErrNotExist) {
			return prepareOutcome{err: err}
		}
	}
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	if timeout <= 0 {
		return prepareOutcome{err: errors.New("the lease carries no command timeout")}
	}
	commit := lease.GetStartHead()
	setup, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if !gitdiff.IsObjectID(commit) {
		return prepareOutcome{err: fmt.Errorf("start head %q is not a commit hash", commit)}
	}
	if err := r.layout.ensureMirror(setup, r.cfg.Remote); err != nil {
		return prepareOutcome{err: err}
	}
	if reviewed := lease.GetReviewedHead(); reviewed != "" {
		if !gitdiff.IsObjectID(reviewed) || p.role.Access != agent.ReadOnly {
			return prepareOutcome{err: errors.New("reviewed head requires a commit hash and a read-only role")}
		}
		p.inputs, err = r.recheckInputs(setup, reviewed, commit)
		if err != nil {
			return prepareOutcome{err: err}
		}
		for name := range p.inputs {
			if _, exists := lease.GetFiles()[name]; exists {
				return prepareOutcome{err: fmt.Errorf("lease file %q is reserved for the rebase comparison", name)}
			}
		}
	}
	review := usesReviewCheckout(lease.GetRole())
	switch {
	case review:
		p.worktree = r.layout.leaseCheckout(lease)
		if err := r.layout.ensureReviewCheckout(setup, p.worktree, commit); err != nil {
			return prepareOutcome{err: err}
		}
		r.cleanupOlderReviews(setup, lease)
	case !usesWorld(p.role):
		p.worktree, err = r.layout.ensureWorktree(setup, lease.GetWorkItem(), commit)
		if err != nil {
			return prepareOutcome{err: err}
		}
	}
	if p.role.Access == agent.Write {
		if p.worktreeGit, err = r.worktreeGitArgs(setup, p.worktree); err != nil {
			return prepareOutcome{err: err}
		}
		if err := r.checkoutDeliveryHead(setup, lease, p.worktreeGit); err != nil {
			return prepareOutcome{err: err}
		}
	}
	if !review && !usesWorld(p.role) && p.role.Access != agent.Write {
		worktreeGit, err := r.worktreeGitArgs(setup, p.worktree)
		if err != nil {
			return prepareOutcome{err: err}
		}
		if err := r.alignReadOnlyWorktree(setup, lease.GetWorkItem(), worktreeGit, commit); err != nil {
			return prepareOutcome{err: err}
		}
	}
	tree, err := r.commitTree(setup, commit)
	if err != nil {
		return prepareOutcome{err: err}
	}
	env, outcome := r.prepareEnvironment(ctx, lease, commit, tree, timeout, usesWorld(p.role))
	if outcome.err != nil {
		return outcome
	}
	p.env = env
	if p.role.Role == "journey-runner" {
		if err := r.prepareJourneyWorld(ctx, lease, env); err != nil {
			return prepareOutcome{err: err}
		}
	}
	if usesWorld(p.role) {
		docs, cancel := context.WithTimeout(ctx, timeout)
		p.worktree, err = r.prepareWorldDocs(docs, lease)
		cancel()
		if err != nil {
			return prepareOutcome{err: err}
		}
	}
	if p.role.Access == agent.Write {
		if err := r.prepareDelivery(ctx, lease, p); err != nil {
			return prepareOutcome{err: err}
		}
		brief := p.brief
		var resume *agent.Session
		if lease.GetResumeSession() != "" && p.harness.Capabilities().Resume {
			session := agent.Session(lease.GetResumeSession())
			brief, resume = lease.GetResumeBrief(), &session
		}
		if cause, err := r.prepareLaunch(p, brief, resume); err != nil {
			return prepareOutcome{err: err, cause: cause}
		}
	}
	if err := r.prepareHarnessClosure(ctx, p, timeout); err != nil {
		return prepareOutcome{err: err}
	}
	return prepareOutcome{step: p}
}

// A scratch folder left by an interrupted start holds nothing the next
// unit may see. Release it during prepare so an in-place fallback runs outside mu.
func (r *Runner) clearTurnScratch(lease *apiv1.Lease) error {
	return r.layout.remove(r.layout.scratchDir(lease.GetWorkItem(), lease.GetAttemptId()))
}

func (r *Runner) prepareHarnessClosure(ctx context.Context, p *prepared, timeout time.Duration) error {
	// The harness comes from the runner's own closure, never from the commit's.
	if root := sandbox.StoreRoot(p.launch.Argv[0]); root != "" {
		inspect, cancelInspect := context.WithTimeout(ctx, timeout)
		defer cancelInspect()
		var err error
		p.harnessClosure, err = r.closure(inspect, nil, root)
		return err
	}
	return nil
}

func (d *diskLayout) leaseCheckout(lease *apiv1.Lease) string {
	if usesReviewCheckout(lease.GetRole()) {
		return d.reviewCheckout(lease.GetWorkItem(), lease.GetStartHead())
	}
	return d.worktree(lease.GetWorkItem())
}

func (r *Runner) cleanupOlderReviews(ctx context.Context, lease *apiv1.Lease) {
	item := lease.GetWorkItem()
	paths, err := r.layout.reviewCheckouts(item)
	if err != nil {
		slog.Warn("list review checkouts for work item", "work_item", item, "error", err)
		return
	}
	r.mu.Lock()
	keep := map[string]bool{r.layout.leaseCheckout(lease): true}
	for _, a := range r.attempts {
		if a.phase != ended && a.lease.GetWorkItem() == item && usesReviewCheckout(a.lease.GetRole()) {
			keep[r.layout.leaseCheckout(a.lease)] = true
		}
	}
	obsolete := slices.DeleteFunc(paths, func(path string) bool { return keep[path] })
	r.mu.Unlock()
	// startWaiting holds other preparations for this item until this one ends.
	for _, path := range obsolete {
		r.layout.cleanup(path)
	}
	if len(obsolete) != 0 {
		r.layout.pruneReleasedWorktrees(ctx)
	}
}

// prepareEnvironment realises the head's shell, classifies Nix failures by
// ancestry and seeds the WorkItem's cache under the resulting identity.
func (r *Runner) prepareEnvironment(ctx context.Context, lease *apiv1.Lease, commit, tree string, timeout time.Duration, world bool) (sandbox.Env, prepareOutcome) {
	env, err := r.realise(ctx, lease.GetWorkItem(), tree, lease.GetEnvironment().GetShell(), timeout)
	if err != nil {
		var envErr *envError
		if !errors.As(err, &envErr) {
			return env, prepareOutcome{err: err}
		}
		// A timed-out realisation still needs to classify the failure by ancestry.
		ancestry, cancelAncestry := context.WithTimeout(ctx, timeout)
		defer cancelAncestry()
		onDefault, checkErr := r.isDefaultBranchCommit(ancestry, commit)
		if checkErr != nil {
			return env, prepareOutcome{err: checkErr}
		}
		return env, prepareOutcome{err: err, defaultBranch: onDefault, tree: tree}
	}
	if world {
		// A world's attempt has no cache of its own to seed.
		return env, prepareOutcome{}
	}
	// Seeding has its own bound so the closure lookup keeps its full timeout.
	err = r.seedItemCache(ctx, lease, env)
	if err != nil {
		return env, prepareOutcome{err: err}
	}
	return env, prepareOutcome{}
}

// prepareRole resolves the lease's launch inputs before preparing its brief.
func (r *Runner) prepareRole(lease *apiv1.Lease) (*prepared, error) {
	id, item, role := lease.GetAttemptId(), lease.GetWorkItem(), lease.GetRole()
	profile, harness, model, err := r.attemptHarness(lease)
	if err != nil {
		return nil, err
	}
	if !attemptIDPattern.MatchString(id) || !pathname.ValidComponent(item) ||
		!pathname.ValidComponent(profile.Harness) || !pathname.ValidComponent(role) {
		return nil, fmt.Errorf("lease %q has an invalid identity", id)
	}
	tmpl, err := r.loadRole(role)
	if err != nil {
		return nil, err
	}
	dir := r.layout.roleDir(profile.Harness, role)
	// The directory is shared by attempts of this harness and role.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &prepared{profile: profile, harness: harness, harnessName: profile.Harness, model: model, role: tmpl, launchDir: dir}, nil
}

// prepareLaunch owns the failure cause, which callers pass on when settling a turn.
func (r *Runner) prepareLaunch(p *prepared, brief string, resume *agent.Session) (apitransport.TerminalCause, error) {
	spec := agent.Spec{
		Profile:        p.profile,
		ModelID:        p.model,
		Brief:          brief,
		LaunchDir:      p.launchDir,
		LaunchPath:     sandboxlayout.LaunchDir,
		Dirs:           []agent.Dir{{Path: sandboxlayout.WorkDir, Access: p.role.Access}, {Path: sandboxlayout.OutDir, Access: agent.Write}},
		Access:         p.role.Access,
		RunnerCommands: servesWorld(p.role),
		ToolServer: &agent.ToolServer{
			Name:           sandboxlayout.TrackerCommand,
			Command:        []string{filepath.Join(sandboxlayout.RunnerBinDir, sandboxlayout.TrackerCommand)},
			Tools:          []string{runnerclient.SearchIssues, runnerclient.ReadIssue, runnerclient.ReadDiff},
			MaxResultBytes: apitransport.MaxMessageSize,
		},
		Resume:       resume,
		Instructions: p.role.SandboxInstructions(),
		Web:          p.role.Web,
		ResultSchema: p.role.Schema(),
	}
	launch, err := p.harness.Prepare(spec)
	if err != nil {
		return apitransport.CauseExecution, err
	}
	if len(launch.Argv) == 0 {
		return apitransport.CauseExecution, errors.New("the adapter returned no command")
	}
	p.launch, p.resume = launch, resume
	return "", nil
}

func validateDeliveryLease(lease *apiv1.Lease) error {
	if lease.GetResumeSession() != "" && lease.GetResumeBrief() == "" {
		return errors.New("the delivery lease carries a session without a resume brief")
	}
	if lease.GetRoundLimit() <= 0 {
		return errors.New("the delivery lease carries no positive round limit")
	}
	if len(lease.GetCheck().GetArgs()) == 0 {
		return errors.New("the delivery lease carries no check command")
	}
	for _, command := range append([]*apiv1.Command{
		lease.GetPrepare(),
		lease.GetContext(),
		lease.GetRefresh(),
		lease.GetFocused(),
		lease.GetCheck(),
	}, lease.GetFix()...) {
		if command.GetHost() {
			return errors.New("delivery commands must run in a sandbox")
		}
	}
	return nil
}

func (r *Runner) prepareDelivery(ctx context.Context, lease *apiv1.Lease, p *prepared) error {
	if args := lease.GetFocused().GetArgs(); len(args) != 0 {
		var brief strings.Builder
		brief.WriteString("\n\n## Focused check\n\nRun this command in the worktree. Each line is one Go-quoted argument. Decode the quoted values and append any test selectors needed.\n")
		for _, arg := range args {
			fmt.Fprintf(&brief, "\n    %s", strconv.Quote(arg))
		}
		p.brief += brief.String() + "\n"
	}
	if command := lease.GetPrepare(); len(command.GetArgs()) != 0 {
		state, spec, err := r.targetCommand(ctx, lease, sandbox.Fetch, "prepare", command, nil, p.env)
		if err != nil {
			return err
		}
		if state.Failed || state.ExitStatus != 0 {
			return fmt.Errorf("prepare command failed: %s", commandLogTail(spec.Stderr))
		}
	}
	command := lease.GetContext()
	if len(command.GetArgs()) == 0 {
		return nil
	}
	state, spec, err := r.targetCommand(ctx, lease, sandbox.Check, "context", command, []byte(`{"paths":[]}`), p.env)
	if err != nil {
		return err
	}
	if state.Failed || state.ExitStatus != 0 {
		return fmt.Errorf("context command failed: %s", commandLogTail(spec.Stderr))
	}
	output, err := os.ReadFile(spec.Stdout)
	if err != nil {
		return err
	}
	tree, cancel := context.WithTimeout(ctx, time.Duration(lease.GetCommandTimeoutMillis())*time.Millisecond)
	defer cancel()
	listing, err := runGit(tree, "--git-dir", r.layout.mirror(), "ls-tree", "-rz", lease.GetStartHead())
	if err != nil {
		return err
	}
	paths := make(map[string]bool)
	for entry := range strings.SplitSeq(listing, "\x00") {
		meta, path, ok := strings.Cut(entry, "\t")
		if ok && strings.HasPrefix(meta, "100") {
			paths[path] = true
		}
	}
	files, err := target.ParseContextFiles(output, func(path string) bool { return paths[path] })
	if err != nil {
		return fmt.Errorf("context files: %w", err)
	}
	if len(files) != 0 {
		var pack strings.Builder
		pack.WriteString("\n\n## Context pack\n\n")
		for _, file := range files {
			fmt.Fprintf(&pack, "- %s (%s)\n", field.Neutralise(file.Path), file.Reason)
		}
		p.brief += pack.String()
	}
	return nil
}

// checkoutDeliveryHead preserves compatible local edits and refuses to
// overwrite conflicting work. A checkout already at the lease head is a no-op.
func (r *Runner) checkoutDeliveryHead(ctx context.Context, lease *apiv1.Lease, worktreeGit []string) error {
	commit := lease.GetStartHead()
	head, err := runGit(ctx, append(slices.Clone(worktreeGit), "rev-parse", "--verify", "HEAD")...)
	if err != nil || head == commit {
		return err
	}
	var recorded bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pushes
		WHERE work_item = ? AND start_head = ? AND commit_hash = ? AND kind = ?)`,
		lease.GetWorkItem(), head, commit, pushPassing).Scan(&recorded); err != nil {
		return err
	}
	if recorded {
		// A previous delivery published this exact tree but may have stopped
		// before updating the local index. Verify the files are still here.
		heldTree, err := r.worktreeTree(ctx, worktreeGit)
		if err != nil {
			return err
		}
		tree, err := r.commitTree(ctx, commit)
		if err != nil {
			return err
		}
		if heldTree == tree {
			return advanceDeliveryWorktree(ctx, lease, worktreeGit, commit)
		}
	}
	_, err = runGit(ctx, append(slices.Clone(worktreeGit), "checkout", "--detach", "--no-overwrite-ignore", commit)...)
	return err
}

// alignReadOnlyWorktree advances a clean checkout without discarding uncommitted
// files or making local commits unreachable. An aligned checkout is a no-op on repeat.
func (r *Runner) alignReadOnlyWorktree(ctx context.Context, workItem string, worktreeGit []string, commit string) error {
	head, err := runGit(ctx, append(slices.Clone(worktreeGit), "rev-parse", "--verify", "HEAD")...)
	if err != nil {
		return err
	}
	status, err := runGit(ctx, append(slices.Clone(worktreeGit), "status", "--porcelain", "--untracked-files=all")...)
	if err != nil {
		return err
	}
	if status == "" {
		if head == commit {
			return nil
		}
		_, err := runGit(ctx, append(slices.Clone(worktreeGit), "merge-base", "--is-ancestor", "HEAD", commit)...)
		if err == nil {
			_, err = runGit(ctx, append(slices.Clone(worktreeGit), "checkout", "--detach", "--no-overwrite-ignore", commit)...)
			return err
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return err
		}
	}
	slog.Warn("read-only attempt is using the existing worktree checkout", "work_item", workItem, "head", head, "start_head", commit)
	return nil
}

// reload realises the shell of the tree that the worktree would commit, for the
// reload after a turn. A tree that equals the last one evaluated calls no Nix.
// The caller holds the build slot.
func (r *Runner) reload(ctx context.Context, lease *apiv1.Lease, worktreeGit []string) (sandbox.Env, error) {
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	if timeout <= 0 {
		return sandbox.Env{}, errors.New("the lease carries no command timeout")
	}
	setup, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tree, err := r.worktreeTree(setup, worktreeGit)
	if err != nil {
		return sandbox.Env{}, err
	}
	return r.realise(ctx, lease.GetWorkItem(), tree, lease.GetEnvironment().GetShell(), timeout)
}

func (r *Runner) targetCommand(ctx context.Context, lease *apiv1.Lease, profile sandbox.Profile, op string, command *apiv1.Command, input []byte, env sandbox.Env) (unitState, unitSpec, error) {
	return r.targetCommandIn(ctx, lease, profile, op, command, input, env, r.layout.worktree(lease.GetWorkItem()))
}

func (r *Runner) targetCommandIn(ctx context.Context, lease *apiv1.Lease, profile sandbox.Profile, op string, command *apiv1.Command, input []byte, env sandbox.Env, worktree string) (unitState, unitSpec, error) {
	return r.runSandboxCommand(ctx, lease, profile, op, command.GetArgs(), input, env, worktree, commandOptions{
		timeout: time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond,
	})
}

type commandOptions struct {
	timeout    time.Duration
	output     string
	devices    []string
	requestDir string
}

func (r *Runner) runSandboxCommand(ctx context.Context, lease *apiv1.Lease, profile sandbox.Profile, op string, args []string, input []byte, env sandbox.Env, worktree string, options commandOptions) (state unitState, spec unitSpec, err error) {
	if err := ctx.Err(); err != nil {
		return unitState{}, unitSpec{}, err
	}
	scratch := r.layout.scratchDir(lease.GetWorkItem(), string(profile)+"-"+lease.GetAttemptId())
	if err := r.layout.remove(scratch); err != nil {
		return unitState{}, unitSpec{}, err
	}
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return unitState{}, unitSpec{}, err
	}
	defer func() {
		var stop *commandStopError
		if !errors.As(err, &stop) {
			r.layout.cleanup(scratch)
		}
	}()
	spec, err = r.commandUnit(lease, profile, op, args, input, env, worktree, options)
	if err != nil {
		return unitState{}, unitSpec{}, err
	}
	state, err = r.runTargetUnit(ctx, lease, op, spec, options)
	return state, spec, err
}

// runRecordedCommand associates a completed command with the machine snapshot at its start.
func (r *Runner) runRecordedCommand(ctx context.Context, id, op string, spec unitSpec) (unitState, error) {
	r.mu.Lock()
	digest := r.machineDigest
	r.mu.Unlock()
	state, err := r.runCommand(ctx, spec)
	if err == nil {
		if spec.Slice == vmSlice {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.attempts[id] == nil {
				return state, fmt.Errorf("world command %s has no held attempt %s", op, id)
			}
		}
		err = r.recordCommandResult(id, op, digest, state, spec.Slice == hostSlice || spec.Slice == vmSlice)
	}
	return state, err
}

// commandUnit describes the unit of one target command in the Fetch or Check
// profile, run in env with the work item's worktree and cache writable. The
// caller creates the scratch folder the box names and removes it when the unit ends.
func (r *Runner) commandUnit(lease *apiv1.Lease, profile sandbox.Profile, op string, args []string, input []byte, env sandbox.Env, worktree string, options commandOptions) (unitSpec, error) {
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
		Env:           env,
		Tools:         r.cfg.Sandbox,
		Profile:       profile,
		Work:          worktree,
		WorkWrite:     true,
		Cache:         r.layout.cacheDir(item),
		Scratch:       r.layout.scratchDir(item, string(profile)+"-"+id),
		Etc:           r.layout.etcDir(),
		Mirror:        r.layout.mirror(),
		CacheVariable: lease.GetEnvironment().GetCacheVariable(),
		Output:        options.output,
		Devices:       options.devices,
	}
	argv, err := box.Argv(args)
	if err != nil {
		return unitSpec{}, err
	}
	spec := unitSpec{
		Name:    prefix + id,
		Slice:   slice,
		Dir:     box.Work,
		Argv:    argv,
		Limits:  r.cfg.Limits,
		Runtime: options.timeout,
	}
	err = r.commandFiles(lease, op, input, &spec, options)
	return spec, err
}

// commandFiles puts the operation's files beside its outputs in the work item's reports.
func (r *Runner) commandFiles(lease *apiv1.Lease, op string, input []byte, spec *unitSpec, options commandOptions) error {
	if options.requestDir != "" {
		spec.Stdin, spec.Stdout, spec.Stderr = requestFiles(options.requestDir)
		return spec.writeInputAndLog(input)
	}
	return spec.writeStreams(r.layout.reportsDir(lease.GetWorkItem(), lease.GetAttemptId()), op, input)
}

func (spec *unitSpec) writeStreams(dir, op string, input []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	spec.Stdin = filepath.Join(dir, op+".in")
	spec.Stdout = filepath.Join(dir, op+".out")
	spec.Stderr = filepath.Join(dir, op+".err")
	return spec.writeInputAndLog(input)
}

// writeInputAndLog writes the input and empties the log of a unit whose
// standard streams are set. A repeated operation replaces both; the supervisor
// truncates stdout when it starts the unit.
func (spec *unitSpec) writeInputAndLog(input []byte) error {
	if err := os.WriteFile(spec.Stdin, input, 0o600); err != nil {
		return err
	}
	return os.WriteFile(spec.Stderr, nil, 0o600)
}

// hostUnit describes a target command in the host's namespaces. The caller
// supplies the selected operation's timeout and path to its standard input.
func (r *Runner) hostUnit(lease *apiv1.Lease, args []string, env sandbox.Env, trusted bool, stdin string, timeout time.Duration) (unitSpec, error) {
	id, item := lease.GetAttemptId(), lease.GetWorkItem()
	if err := validateCommandIdentity(id, item); err != nil {
		return unitSpec{}, err
	}
	dir, home, cache := r.layout.worktree(item), r.layout.homeDir(item), r.layout.cacheDir(item)
	if trusted {
		dir, home, cache = r.layout.trustedMain(), r.layout.trustedHome(), r.layout.sharedCache(env.ID)
	}
	reports := r.layout.reportsDir(item, id)
	spec := unitSpec{
		Name:    hostPrefix + id,
		Slice:   hostSlice,
		Dir:     dir,
		Stdin:   stdin,
		Stdout:  filepath.Join(reports, "host.out"),
		Stderr:  filepath.Join(reports, "host.err"),
		Runtime: timeout,
	}
	return r.hostCommandUnit(spec, args, env, home, cache, lease.GetEnvironment().GetCacheVariable())
}

func (r *Runner) hostCommandUnit(spec unitSpec, args []string, env sandbox.Env, home, cache, cacheVariable string) (unitSpec, error) {
	if r.layout.runtimeRoot == "" {
		return unitSpec{}, errors.New("XDG_RUNTIME_DIR is required for a host unit")
	}
	account, err := r.currentUser()
	if err != nil {
		return unitSpec{}, fmt.Errorf("look up runner user: %w", err)
	}
	host := sandbox.Host{
		Env:           env,
		EnvBin:        r.cfg.Sandbox.Env,
		CABundle:      r.cfg.Sandbox.CABundle,
		Home:          home,
		Runtime:       r.layout.hostRuntime(spec.Name),
		User:          account.Username,
		Cache:         cache,
		CacheVariable: cacheVariable,
		Path:          r.cfg.HostPath,
	}
	argv, err := host.Argv(args)
	if err != nil {
		return unitSpec{}, err
	}
	// A repeat reuses the owner's home and the same named runtime directory.
	if err := os.MkdirAll(home, 0o700); err != nil {
		return unitSpec{}, err
	}
	if err := os.MkdirAll(host.Runtime, 0o700); err != nil {
		return unitSpec{}, err
	}
	spec.Argv, spec.Limits = argv, r.cfg.Limits
	return spec, nil
}

func validateCommandIdentity(id, item string) error {
	if !attemptIDPattern.MatchString(id) || !pathname.ValidComponent(item) {
		return fmt.Errorf("lease %q has an invalid identity", id)
	}
	return nil
}
