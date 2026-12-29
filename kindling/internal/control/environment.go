package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

type shellRealization struct {
	busy chan struct{}
	env  sandbox.Env
}

func (s *Kindling) profilesDir() string {
	return filepath.Join(s.config().StateDir, "shells")
}

// loadEnv selects the checkout's tree, or the tree the next commit would
// contain. A broken declaration returns the default branch's own environment
// with a repair report. Callers check the report before running target checks.
func (s *Kindling) loadEnv(ctx context.Context, j *job, work string, prospective bool) (sandbox.Env, string, error) {
	defer j.showStep("loading the development shell")()
	ctx, cancel := context.WithTimeout(ctx, s.config().Limits.AttemptTimeout.Duration)
	defer cancel()

	var tree string
	var err error
	if prospective {
		tree, err = s.ws.WorktreeTree(ctx, work)
	} else {
		tree, err = s.ws.Git(ctx, work, nil, "rev-parse", "HEAD^{tree}")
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

	base, err := s.ws.CheckoutBase(ctx, j.issue, s.defaultRef())
	if err != nil {
		return sandbox.Env{}, "", err
	}
	tree, err = s.ws.Git(ctx, base, nil, "rev-parse", "HEAD^{tree}")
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

func (s *Kindling) realizeShell(ctx context.Context, work, tree string) (sandbox.Env, error) {
	value, _ := s.shells.LoadOrStore(tree, &shellRealization{busy: make(chan struct{}, 1)})
	shell := value.(*shellRealization)
	select {
	case shell.busy <- struct{}{}:
		defer func() { <-shell.busy }()
	case <-ctx.Done():
		return sandbox.Env{}, ctx.Err()
	}

	dir, err := filepath.Abs(filepath.Join(s.profilesDir(), tree))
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

func (s *Kindling) realizeTree(ctx context.Context, work, tree, profile string) (sandbox.Env, error) {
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
	if err := s.ws.MaterializeTree(ctx, work, tree, source); err != nil {
		return sandbox.Env{}, err
	}
	return sandbox.LoadEnv(ctx, source, tree, profile)
}

// The pending check refreshes the environment itself. Preparing a resumed
// worktree again could change the edits the check is meant to judge.
func (s *Kindling) prepareJobWork(ctx context.Context, j *job, work string) (sandbox.Env, string, error) {
	if _, resuming := j.resumedWork(); resuming {
		return s.loadEnv(ctx, j, work, false)
	}
	return s.prepare(ctx, j, work)
}
