package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// issueTree is a jobs.Work of one job.
type issueTree struct {
	s    *Kindling
	j    *job
	path string
	env  sandbox.Env
}

func (t *issueTree) Dir() string { return t.path }

func (t *issueTree) EnvID() string { return t.env.ID }

func (t *issueTree) Provides(tool string) bool { return t.env.Has(tool) }

func (t *issueTree) Install(ctx context.Context) (string, error) {
	argv := t.s.config().Commands.Prepare
	if len(argv) == 0 {
		return "", nil
	}
	_, failure, err := t.s.runCommand(ctx, t.j, "prepare", argv, t.env, t.path, true)
	return failure, err
}

func (t *issueTree) Refresh(ctx context.Context) (string, error) {
	return t.s.refresh(ctx, t.j, &t.env, t.path, true)
}

func (t *issueTree) Shell(ctx context.Context, staged bool) (string, error) {
	env, report, err := t.s.loadEnv(ctx, t.j, t.path, staged)
	if err == nil && (report == "" || t.env.ID == "") {
		t.env = env
	}
	return report, err
}

func (t *issueTree) Prepare(ctx context.Context) (string, error) {
	env, report, err := t.s.prepareJobWork(ctx, t.j, t.path)
	t.env = env
	return report, err
}

func (t *issueTree) Check(ctx context.Context, conflicted []string, reload bool) (bool, string, error) {
	if reload {
		return t.s.checkReloaded(ctx, t.j, &t.env, t.path, conflicted)
	}
	return t.s.checkWork(ctx, t.j, &t.env, t.path, conflicted)
}
