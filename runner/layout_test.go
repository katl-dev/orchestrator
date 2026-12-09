package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid",
		"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestRunnerMirrorAndWorktrees(t *testing.T) {
	ctx := t.Context()
	parent := t.TempDir()
	remote, source := filepath.Join(parent, "remote.git"), filepath.Join(parent, "source")
	fixtureGit(t, parent, "init", "--bare", remote)
	fixtureGit(t, parent, "init", source)
	fixtureGit(t, source, "commit", "--allow-empty", "-m", "first")
	fixtureGit(t, source, "push", remote, "HEAD:refs/heads/main")
	root := t.TempDir()
	layout := diskLayout{root: root}
	if err := layout.ensureMirror(ctx, remote); err != nil {
		t.Fatal(err)
	}
	first := fixtureGit(t, source, "rev-parse", "HEAD")
	src, err := layout.ensureWorktree(ctx, "1", "refs/heads/main")
	if err != nil || src != filepath.Join(root, "work", "wi-1", "src") {
		t.Fatalf("first worktree = %q (error %v)", src, err)
	}
	if head := fixtureGit(t, src, "rev-parse", "HEAD"); head != first {
		t.Fatalf("first worktree HEAD = %s, want %s", head, first)
	}

	fixtureGit(t, source, "commit", "--allow-empty", "-m", "second")
	fixtureGit(t, source, "push", remote, "HEAD:refs/heads/main")
	second := fixtureGit(t, source, "rev-parse", "HEAD")
	if err := layout.ensureMirror(ctx, remote); err != nil {
		t.Fatal(err)
	}
	again, err := layout.ensureWorktree(ctx, "1", "refs/heads/main")
	if err != nil || again != src || fixtureGit(t, src, "rev-parse", "HEAD") != first {
		t.Fatalf("existing worktree moved or was replaced: %q (error %v)", again, err)
	}

	corrupt := filepath.Join(root, "work", "wi-2", "src")
	if err := os.MkdirAll(corrupt, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corrupt, "partial"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	repaired, err := layout.ensureWorktree(ctx, "2", "refs/heads/main")
	if err != nil || repaired != corrupt {
		t.Fatalf("repaired worktree = %q (error %v)", repaired, err)
	}
	if head := fixtureGit(t, repaired, "rev-parse", "HEAD"); head != second {
		t.Fatalf("repaired worktree HEAD = %s, want fetched commit %s", head, second)
	}
	for _, component := range []string{"..", "a/b"} {
		if got, err := layout.ensureWorktree(ctx, component, "refs/heads/main"); err == nil {
			t.Errorf("invalid component %q produced %q", component, got)
		}
	}
}
