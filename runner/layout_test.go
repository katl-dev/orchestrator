package runner

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	fixtureGit(t, parent, "init", "--bare", "--initial-branch=main", remote)
	fixtureGit(t, parent, "init", source)
	fixtureGit(t, source, "commit", "--allow-empty", "-m", "first")
	fixtureGit(t, source, "push", remote, "HEAD:refs/heads/main")
	root := t.TempDir()
	layout := diskLayout{root: root}
	t.Cleanup(func() { _ = setWritable(layout.trustedMain(), true) })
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

func TestTrustedMain(t *testing.T) {
	ctx := t.Context()
	parent := t.TempDir()
	remote, source := filepath.Join(parent, "remote.git"), filepath.Join(parent, "source")
	fixtureGit(t, parent, "init", "--bare", "--initial-branch=main", remote)
	fixtureGit(t, parent, "init", "--initial-branch=main", source)
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(source, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	push := func(message string) string {
		t.Helper()
		fixtureGit(t, source, "add", "-A")
		fixtureGit(t, source, "commit", "-m", message)
		fixtureGit(t, source, "push", remote, "HEAD:refs/heads/main")
		return strings.TrimSpace(fixtureGit(t, source, "rev-parse", "HEAD"))
	}
	write("a.txt", "one\n")
	write("dir/b.txt", "bee\n")
	first := push("first")

	root := t.TempDir()
	layout := diskLayout{root: root}
	trusted := layout.trustedMain()
	t.Cleanup(func() { _ = setWritable(trusted, true) })
	head := func() string {
		t.Helper()
		return strings.TrimSpace(fixtureGit(t, trusted, "rev-parse", "HEAD"))
	}
	content := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(trusted, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if err := layout.ensureMirror(ctx, remote); err != nil {
		t.Fatal(err)
	}
	if trusted != filepath.Join(root, "trusted", "main") || head() != first {
		t.Fatalf("trusted/main HEAD = %s, want %s", head(), first)
	}

	write("a.txt", "two\n")
	write("c.txt", "see\n")
	second := push("second")
	if err := layout.ensureMirror(ctx, remote); err != nil {
		t.Fatal(err)
	}
	if head() != second || content("a.txt") != "two\n" || content("c.txt") != "see\n" {
		t.Fatalf("trusted/main did not move to %s: HEAD %s, a.txt %q", second, head(), content("a.txt"))
	}

	rootBefore, err := os.Stat(trusted)
	if err != nil {
		t.Fatal(err)
	}
	fileBefore, err := os.Stat(filepath.Join(trusted, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := layout.ensureMirror(ctx, remote); err != nil {
		t.Fatal(err)
	}
	rootAfter, err := os.Stat(trusted)
	if err != nil {
		t.Fatal(err)
	}
	fileAfter, err := os.Stat(filepath.Join(trusted, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if head() != second || !os.SameFile(rootBefore, rootAfter) || !os.SameFile(fileBefore, fileAfter) ||
		!fileBefore.ModTime().Equal(fileAfter.ModTime()) {
		t.Fatal("a repeat changed trusted/main")
	}

	for _, name := range []string{".", "dir", "a.txt", "dir/b.txt", "c.txt"} {
		info, err := os.Stat(filepath.Join(trusted, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o222 != 0 {
			t.Errorf("%s has write bits: %v", name, info.Mode())
		}
	}
	if os.Geteuid() != 0 {
		for _, name := range []string{"a.txt", "dir/b.txt"} {
			if f, err := os.OpenFile(filepath.Join(trusted, name), os.O_WRONLY, 0); !errors.Is(err, fs.ErrPermission) {
				if err == nil {
					_ = f.Close()
				}
				t.Errorf("opening %s for writing: %v, want a permission error", name, err)
			}
		}
		for _, name := range []string{"new.txt", "dir/new.txt"} {
			if f, err := os.Create(filepath.Join(trusted, name)); !errors.Is(err, fs.ErrPermission) {
				if err == nil {
					_ = f.Close()
				}
				t.Errorf("creating %s: %v, want a permission error", name, err)
			}
		}
	}

	if err := setWritable(trusted, true); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(trusted); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(trusted, "stray"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := layout.ensureMirror(ctx, remote); err != nil {
		t.Fatal(err)
	}
	if head() != second || content("a.txt") != "two\n" {
		t.Fatalf("replaced trusted/main HEAD = %s, want %s", head(), second)
	}
	if _, err := os.Stat(filepath.Join(trusted, "stray")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stray directory survived: %v", err)
	}
	if info, err := os.Stat(trusted); err != nil || info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("recreated trusted/main is writable: %v (error %v)", info, err)
	}
}
