package attempt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// Tree is a jobs.Work of one job.
type Tree struct {
	s    *Runner
	j    *Job
	path string
	env  sandbox.Env
}

// Env is the shell the tree last loaded.
func (t *Tree) Env() sandbox.Env { return t.env }

func (t *Tree) Dir() string { return t.path }

func (t *Tree) EnvID() string { return t.env.ID }

func (t *Tree) Provides(tool string) bool { return t.env.Has(tool) }

func (t *Tree) Install(ctx context.Context) (string, error) {
	argv := t.s.Config().Commands.Prepare
	if len(argv) == 0 {
		return "", nil
	}
	_, failure, err := t.s.RunCommand(ctx, t.j, "prepare", argv, t.env, t.path, true)
	return failure, err
}

func (t *Tree) Refresh(ctx context.Context) (string, error) {
	return t.s.refresh(ctx, t.j, &t.env, t.path, true)
}

func (t *Tree) Shell(ctx context.Context, staged bool) (string, error) {
	env, report, err := t.s.LoadEnv(ctx, t.j, t.path, staged)
	if err == nil && (report == "" || t.env.ID == "") {
		t.env = env
	}
	return report, err
}

func (t *Tree) Prepare(ctx context.Context) (string, error) {
	env, report, err := t.s.prepareJobWork(ctx, t.j, t.path)
	t.env = env
	return report, err
}

func (t *Tree) Check(ctx context.Context, conflicted []string, reload bool) (bool, string, error) {
	if reload {
		return t.s.checkReloaded(ctx, t.j, &t.env, t.path, conflicted)
	}
	return t.s.checkWork(ctx, t.j, &t.env, t.path, conflicted)
}

type shellRealization struct {
	busy chan struct{}
	env  sandbox.Env
}

// Tree is the job's worktree at dir, with no shell loaded.
func (s *Runner) Tree(j *Job, dir string) *Tree { return &Tree{s: s, j: j, path: dir} }

// ProfilesDir holds the roots of the realised shells.
func (s *Runner) ProfilesDir() string {
	return filepath.Join(s.Config().StateDir, "shells")
}

// LoadEnv selects the checkout's tree, or the tree the next commit would
// contain. A broken declaration returns the default branch's own environment
// with a repair report. Callers check the report before running target checks.
func (s *Runner) LoadEnv(ctx context.Context, j *Job, work string, prospective bool) (sandbox.Env, string, error) {
	defer j.ShowStep("loading the development shell")()
	ctx, cancel := context.WithTimeout(ctx, s.Config().Limits.AttemptTimeout.Duration)
	defer cancel()

	var tree string
	var err error
	if prospective {
		tree, err = s.Workspace.WorktreeTree(ctx, work)
	} else {
		tree, err = s.Workspace.Git(ctx, work, nil, "rev-parse", "HEAD^{tree}")
	}
	if err != nil {
		return sandbox.Env{}, "", err
	}
	env, err := s.realizeShell(ctx, work, tree)
	if ctx.Err() != nil {
		return sandbox.Env{}, "", ctx.Err()
	}
	if err == nil {
		return env, "", nil
	}
	report := "The development shell no longer loads:\n\n" + err.Error()

	base, err := s.Workspace.CheckoutBase(ctx, j.Issue, s.DefaultRef())
	if err != nil {
		return sandbox.Env{}, "", err
	}
	tree, err = s.Workspace.Git(ctx, base, nil, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return sandbox.Env{}, "", err
	}
	env, err = s.realizeShell(ctx, base, tree)
	if ctx.Err() != nil {
		return sandbox.Env{}, "", ctx.Err()
	}
	if err != nil {
		return sandbox.Env{}, "", fmt.Errorf("the default branch's development shell: %w", err)
	}
	return env, report, nil
}

func (s *Runner) realizeShell(ctx context.Context, work, tree string) (sandbox.Env, error) {
	value, _ := s.shells.LoadOrStore(tree, &shellRealization{busy: make(chan struct{}, 1)})
	shell := value.(*shellRealization)
	select {
	case shell.busy <- struct{}{}:
		defer func() { <-shell.busy }()
	case <-ctx.Done():
		return sandbox.Env{}, ctx.Err()
	}

	dir, err := filepath.Abs(filepath.Join(s.ProfilesDir(), tree))
	if err != nil {
		return sandbox.Env{}, err
	}
	profile := filepath.Join(dir, "profile")
	// A profile that still resolves is the GC root for the cached closure.
	// Recreate a missing root and clear any failed profile generations.
	if id, err := filepath.EvalSymlinks(profile); err == nil && id == shell.env.ID {
		return shell.env, nil
	}
	shell.env = sandbox.Env{}
	if err := os.RemoveAll(dir); err != nil {
		return sandbox.Env{}, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return sandbox.Env{}, err
	}
	env, err := s.realizeTree(ctx, work, tree, profile)
	if err != nil {
		return sandbox.Env{}, errors.Join(err, os.RemoveAll(dir))
	}
	shell.env = env
	return env, nil
}

func (s *Runner) realizeTree(ctx context.Context, work, tree, profile string) (sandbox.Env, error) {
	// A stable basename gives identical Git trees the same Nix source name.
	temp, err := os.MkdirTemp("", "kindling-source-")
	if err != nil {
		return sandbox.Env{}, err
	}
	defer func() { _ = os.RemoveAll(temp) }()
	source := filepath.Join(temp, "source")
	if err := os.Mkdir(source, 0o700); err != nil {
		return sandbox.Env{}, err
	}
	if err := s.Workspace.MaterializeTree(ctx, work, tree, source); err != nil {
		return sandbox.Env{}, err
	}
	return sandbox.LoadEnv(ctx, source, tree, profile)
}

// The pending check refreshes the environment itself. Preparing a resumed
// worktree again could change the edits the check is meant to judge.
func (s *Runner) prepareJobWork(ctx context.Context, j *Job, work string) (sandbox.Env, string, error) {
	if _, resuming := j.ResumedWork(); resuming {
		return s.LoadEnv(ctx, j, work, false)
	}
	return s.prepare(ctx, j, work)
}

// prepare loads the worktree's environment and runs the prepare command in it,
// with network, so the checks that follow can run without it. A non-empty
// report says why the worktree's shell does not load; the prepare command is
// then not run. No model may have run on a failure the caller returns as the
// job's: the issue then retries at the next resync.
func (s *Runner) prepare(ctx context.Context, j *Job, work string) (env sandbox.Env, report string, err error) {
	env, report, err = s.LoadEnv(ctx, j, work, false)
	if err != nil || report != "" || len(s.Config().Commands.Prepare) == 0 {
		return env, report, err
	}
	ok, out, err := s.RunCommand(ctx, j, "prepare", s.Config().Commands.Prepare, env, work, true)
	if err == nil && !ok {
		err = fmt.Errorf("prepare failed: %s", proc.LastLines(out, 3))
	}
	return env, "", err
}

// refresh selects and prepares the tree the next command will see. When a
// refresh changes the tree, repeat for the changed source before checking.
// Retain each usable shell as soon as it loads so a repair can use its tools
// even when dependency preparation fails.
func (s *Runner) refresh(ctx context.Context, j *Job, env *sandbox.Env, work string, force bool) (string, error) {
	reload, cancel := context.WithTimeout(ctx, s.Config().Limits.AttemptTimeout.Duration)
	defer cancel()
	name, argv := "refresh", s.Config().Commands.Refresh
	if len(argv) == 0 {
		name, argv = "prepare", s.Config().Commands.Prepare
	}
	checkDeadline := func(report string, err error) (string, error) {
		if ctx.Err() == nil && errors.Is(reload.Err(), context.DeadlineExceeded) {
			return "Preparing the worktree's development shell exceeded the runtime limit.", nil
		}
		return report, err
	}
	for {
		next, report, err := s.LoadEnv(reload, j, work, true)
		if err != nil || report != "" {
			return checkDeadline(report, err)
		}
		changed := env.Tree != next.Tree
		*env = next
		if len(argv) == 0 || (!force && !changed) {
			return "", nil
		}
		_, report, err = s.RunCommand(reload, j, name, argv, next, work, true)
		if err != nil {
			return checkDeadline(report, err)
		}
		if report != "" {
			return report, nil
		}
		force = false
	}
}

// checkReloaded loads the shell work declares now, which a fixer may have
// repaired or broken, and checks work in it. env is left at the last shell that
// loaded.
func (s *Runner) checkReloaded(ctx context.Context, j *Job, env *sandbox.Env, work string, conflicted []string) (bool, string, error) {
	report, err := s.refresh(ctx, j, env, work, true)
	if err != nil || report != "" {
		return false, report, err
	}
	return s.checkWork(ctx, j, env, work, conflicted)
}

// checkWork fails on any conflict marker left in conflicted, then runs the fix
// commands and the check on work.
func (s *Runner) checkWork(ctx context.Context, j *Job, env *sandbox.Env, work string, conflicted []string) (bool, string, error) {
	markers, err := gitws.ConflictMarkers(work, conflicted)
	if err != nil {
		return false, "", err
	}
	if len(markers) > 0 {
		return false, "Conflict markers remain at:\n\n" + strings.Join(markers, "\n"), nil
	}
	for _, fix := range s.Config().Commands.Fix {
		ok, report, err := s.RunCommand(ctx, j, "fix", fix, *env, work, false)
		if err != nil {
			return false, "", err
		}
		if !ok {
			s.Log.Info("fix command failed; the check reports it", "issue", j.Issue, "command", strings.Join(fix, " "), "report", proc.LastLines(report, 3))
		}
	}
	if report, err := s.refresh(ctx, j, env, work, false); err != nil || report != "" {
		return false, report, err
	}
	return s.RunCommand(ctx, j, "check", s.Config().Commands.Check, *env, work, false)
}
