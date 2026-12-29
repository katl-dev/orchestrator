package gitws

import (
	"context"
	"os/exec"
)

const GitTokenEnv = gitTokenEnv

var CountChangedLines = countChangedLines

func (w *Workspace) GitCommand(ctx context.Context, dir, index string, stdin []byte, args ...string) (*exec.Cmd, error) {
	return w.gitCommand(ctx, dir, index, stdin, args...)
}

func (w *Workspace) Stage(ctx context.Context, dir, index string) error {
	return w.stage(ctx, dir, index)
}

func (w *Workspace) LineDiff(ctx context.Context, from, head string, paths []string) (string, error) {
	return w.lineDiff(ctx, from, head, paths)
}
