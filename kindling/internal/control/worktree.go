package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// workTree is a checkout and the development shell it declares, which the
// agents asked on it and the commands run on it use. Its operations load and
// replace that shell, so a job never holds it.
type workTree interface {
	dir() string
	envID() string // identifies the shell the next turn would run in
	// shell loads the shell of the checked-out commit, or with staged of the
	// tree the next commit would hold. A report says why it does not load; the
	// tree then keeps the shell it had, or takes the base's if it had none.
	shell(ctx context.Context, staged bool) (report string, err error)
	// prepare loads the shell and runs the target's prepare command. A resumed
	// job only loads the shell, leaving the worktree as it was left.
	prepare(ctx context.Context) (report string, err error)
	// install runs the target's prepare command, if any, in the loaded shell. A
	// failure reports a command that ran and failed.
	install(ctx context.Context) (failure string, err error)
	// refresh takes the shell the tree now declares and prepares the tree for
	// it. A report says why it could not.
	refresh(ctx context.Context) (report string, err error)
	// check runs the fix and check commands, failing on conflict markers left
	// in conflicted. With reload it first takes the shell the tree now declares.
	check(ctx context.Context, conflicted []string, reload bool) (passed bool, report string, err error)
	provides(tool string) bool
}

// issueTree is a workTree of one job.
type issueTree struct {
	s    *Kindling
	j    *job
	path string
	env  sandbox.Env
}

func (t *issueTree) dir() string { return t.path }

func (t *issueTree) envID() string { return t.env.ID }

func (t *issueTree) provides(tool string) bool { return t.env.Has(tool) }

func (t *issueTree) install(ctx context.Context) (string, error) {
	argv := t.s.config().Commands.Prepare
	if len(argv) == 0 {
		return "", nil
	}
	_, failure, err := t.s.runCommand(ctx, t.j, "prepare", argv, t.env, t.path, true)
	return failure, err
}

func (t *issueTree) refresh(ctx context.Context) (string, error) {
	return t.s.refresh(ctx, t.j, &t.env, t.path, true)
}

func (t *issueTree) shell(ctx context.Context, staged bool) (string, error) {
	env, report, err := t.s.loadEnv(ctx, t.j, t.path, staged)
	if err == nil && (report == "" || t.env.ID == "") {
		t.env = env
	}
	return report, err
}

func (t *issueTree) prepare(ctx context.Context) (string, error) {
	env, report, err := t.s.prepareJobWork(ctx, t.j, t.path)
	t.env = env
	return report, err
}

func (t *issueTree) check(ctx context.Context, conflicted []string, reload bool) (bool, string, error) {
	if reload {
		return t.s.checkReloaded(ctx, t.j, &t.env, t.path, conflicted)
	}
	return t.s.checkWork(ctx, t.j, &t.env, t.path, conflicted)
}
