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
	t.Cleanup(func() { _ = makeDirsWritable(layout.trustedMain()) })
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

// trustedFixture is a local bare remote, a source clone to commit from and a
// layout whose trusted/main follows the remote's main branch.
type trustedFixture struct {
	t              *testing.T
	remote, source string
	layout         *diskLayout
	trusted        string
}

func newTrustedFixture(t *testing.T) *trustedFixture {
	t.Helper()
	parent := t.TempDir()
	f := &trustedFixture{t: t, remote: filepath.Join(parent, "remote.git"), source: filepath.Join(parent, "source")}
	fixtureGit(t, parent, "init", "--bare", "--initial-branch=main", f.remote)
	fixtureGit(t, parent, "init", "--initial-branch=main", f.source)
	f.layout = &diskLayout{root: t.TempDir()}
	f.trusted = f.layout.trustedMain()
	// A read-only tree cannot be removed by t.TempDir.
	t.Cleanup(func() { _ = makeDirsWritable(f.trusted) })
	return f
}

func (f *trustedFixture) write(name, content string) {
	f.t.Helper()
	path := filepath.Join(f.source, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *trustedFixture) push(message string) string {
	f.t.Helper()
	fixtureGit(f.t, f.source, "add", "-A")
	fixtureGit(f.t, f.source, "commit", "-m", message)
	fixtureGit(f.t, f.source, "push", f.remote, "HEAD:refs/heads/main")
	return strings.TrimSpace(fixtureGit(f.t, f.source, "rev-parse", "HEAD"))
}

func (f *trustedFixture) sync() error { return f.layout.ensureMirror(f.t.Context(), f.remote) }

func (f *trustedFixture) mustSync() {
	f.t.Helper()
	if err := f.sync(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *trustedFixture) head() string {
	f.t.Helper()
	return strings.TrimSpace(fixtureGit(f.t, f.trusted, "rev-parse", "HEAD"))
}

func (f *trustedFixture) content(name string) string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.trusted, name))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

// requireReadOnly fails when any file or directory under trusted/main has a
// write bit, or when an unprivileged process can write through it.
func (f *trustedFixture) requireReadOnly() {
	f.t.Helper()
	err := filepath.WalkDir(f.trusted, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0o222 != 0 {
			f.t.Errorf("%s has write bits: %v", path, info.Mode())
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		return
	}
	for _, name := range []string{"a.txt", "dir/b.txt"} {
		if file, err := os.OpenFile(filepath.Join(f.trusted, name), os.O_WRONLY, 0); !errors.Is(err, fs.ErrPermission) {
			if err == nil {
				_ = file.Close()
			}
			f.t.Errorf("opening %s for writing: %v, want a permission error", name, err)
		}
	}
	for _, name := range []string{"new.txt", "dir/new.txt"} {
		if file, err := os.Create(filepath.Join(f.trusted, name)); !errors.Is(err, fs.ErrPermission) {
			if err == nil {
				_ = file.Close()
			}
			f.t.Errorf("creating %s: %v, want a permission error", name, err)
		}
	}
}

func TestTrustedMain(t *testing.T) {
	f := newTrustedFixture(t)
	f.write("a.txt", "one\n")
	f.write("dir/b.txt", "bee\n")
	first := f.push("first")

	f.mustSync()
	if f.trusted != filepath.Join(f.layout.root, "trusted", "main") || f.head() != first {
		t.Fatalf("trusted/main HEAD = %s, want %s", f.head(), first)
	}
	f.requireReadOnly()

	f.write("a.txt", "two\n")
	f.write("c.txt", "see\n")
	second := f.push("second")
	f.mustSync()
	if f.head() != second || f.content("a.txt") != "two\n" || f.content("c.txt") != "see\n" {
		t.Fatalf("trusted/main did not move to %s: HEAD %s, a.txt %q", second, f.head(), f.content("a.txt"))
	}
	f.requireReadOnly()

	rootBefore, err := os.Stat(f.trusted)
	if err != nil {
		t.Fatal(err)
	}
	fileBefore, err := os.Stat(filepath.Join(f.trusted, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(strings.TrimSpace(fixtureGit(t, f.trusted, "rev-parse", "--absolute-git-dir")), trustedSyncMarker)
	markerBefore, err := os.Stat(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	f.mustSync()
	markerAfter, err := os.Stat(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(markerBefore, markerAfter) || !markerBefore.ModTime().Equal(markerAfter.ModTime()) {
		t.Fatal("a repeat rewrote the sync marker")
	}
	rootAfter, err := os.Stat(f.trusted)
	if err != nil {
		t.Fatal(err)
	}
	fileAfter, err := os.Stat(filepath.Join(f.trusted, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if f.head() != second || !os.SameFile(rootBefore, rootAfter) || !os.SameFile(fileBefore, fileAfter) ||
		!fileBefore.ModTime().Equal(fileAfter.ModTime()) {
		t.Fatal("a repeat changed trusted/main")
	}
	f.requireReadOnly()
}

// An invalid trusted/main, read-only like the real one, is replaced.
func TestTrustedMainReplacesReadOnlyDirectory(t *testing.T) {
	f := newTrustedFixture(t)
	f.write("a.txt", "one\n")
	f.write("dir/b.txt", "bee\n")
	commit := f.push("first")
	if err := os.MkdirAll(filepath.Join(f.trusted, "stray"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(f.trusted, "stray"), f.trusted} {
		if err := os.Chmod(path, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	f.mustSync()
	if f.head() != commit || f.content("a.txt") != "one\n" {
		t.Fatalf("replaced trusted/main HEAD = %s, want %s", f.head(), commit)
	}
	if _, err := os.Stat(filepath.Join(f.trusted, "stray")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stray directory survived: %v", err)
	}
	f.requireReadOnly()
}

// A checkout that stopped before it filled the tree has the right HEAD. The
// next pass must fill it rather than seal it.
func TestTrustedMainFinishesInterruptedCheckout(t *testing.T) {
	f := newTrustedFixture(t)
	f.write("a.txt", "one\n")
	f.write("dir/b.txt", "bee\n")
	commit := f.push("first")
	f.mustSync()

	gitDir := strings.TrimSpace(fixtureGit(t, f.trusted, "rev-parse", "--absolute-git-dir"))
	if err := makeDirsWritable(f.trusted); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.trusted, "dir", "b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(gitDir, trustedSyncMarker)); err != nil {
		t.Fatal(err)
	}
	f.mustSync()
	if f.head() != commit || f.content("dir/b.txt") != "bee\n" {
		t.Fatalf("interrupted checkout was not finished: HEAD %s", f.head())
	}
	f.requireReadOnly()
}

// A checkout that fails after the tree was made writable must not leave it so.
func TestTrustedMainStaysReadOnlyWhenMoveFails(t *testing.T) {
	f := newTrustedFixture(t)
	f.write("a.txt", "one\n")
	f.write("dir/b.txt", "bee\n")
	first := f.push("first")
	f.mustSync()

	gitDir := strings.TrimSpace(fixtureGit(t, f.trusted, "rev-parse", "--absolute-git-dir"))
	lock := filepath.Join(gitDir, "index.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.write("a.txt", "two\n")
	second := f.push("second")
	if err := f.sync(); err == nil {
		t.Fatal("sync succeeded with the index locked")
	}
	if f.head() != first {
		t.Fatalf("HEAD = %s after a failed move, want %s", f.head(), first)
	}
	f.requireReadOnly()

	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	f.mustSync()
	if f.head() != second || f.content("a.txt") != "two\n" {
		t.Fatalf("trusted/main did not recover to %s: HEAD %s", second, f.head())
	}
	f.requireReadOnly()
}

// A symlink where trusted/main or its parent belongs must be replaced, and
// what it points to left alone.
func TestTrustedMainIgnoresSymlinks(t *testing.T) {
	for _, atParent := range []bool{false, true} {
		for _, moved := range []bool{false, true} {
			name := map[bool]string{false: "main", true: "parent"}[atParent] + map[bool]string{false: "-same-head", true: "-new-head"}[moved]
			t.Run(name, func(t *testing.T) {
				f := newTrustedFixture(t)
				f.write("a.txt", "one\n")
				f.write("dir/b.txt", "bee\n")
				first := f.push("first")
				f.mustSync()
				item, err := f.layout.ensureWorktree(t.Context(), "1", first)
				if err != nil {
					t.Fatal(err)
				}
				outside := filepath.Join(item, "a.txt")
				if err := os.WriteFile(outside, []byte("work item\n"), 0o640); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(outside, 0o640); err != nil {
					t.Fatal(err)
				}
				if err := makeDirsWritable(f.trusted); err != nil {
					t.Fatal(err)
				}
				target := ""
				if atParent {
					target = filepath.Dir(item)
					if err := os.RemoveAll(filepath.Join(f.layout.root, "trusted")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, filepath.Join(f.layout.root, "trusted")); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.RemoveAll(f.trusted); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(item, f.trusted); err != nil {
						t.Fatal(err)
					}
				}
				want := first
				if moved {
					f.write("a.txt", "two\n")
					want = f.push("second")
				}
				f.mustSync()
				if info, err := os.Lstat(filepath.Join(f.layout.root, "trusted")); err != nil || !info.IsDir() {
					t.Fatalf("trusted is not a real directory: %v (error %v)", info, err)
				}
				if info, err := os.Lstat(f.trusted); err != nil || !info.IsDir() {
					t.Fatalf("trusted/main is not a directory: %v (error %v)", info, err)
				}
				if atParent {
					if _, err := os.Lstat(filepath.Join(target, "main")); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("sync created main through the symlink: %v", err)
					}
				}
				if f.head() != want {
					t.Fatalf("trusted/main HEAD = %s, want %s", f.head(), want)
				}
				f.requireReadOnly()
				data, err := os.ReadFile(outside)
				info, statErr := os.Stat(outside)
				if err != nil || statErr != nil || string(data) != "work item\n" || info.Mode().Perm() != 0o640 {
					t.Fatalf("work item file changed: %q, %v (errors %v, %v)", data, info, err, statErr)
				}
				if got := strings.TrimSpace(fixtureGit(t, item, "rev-parse", "HEAD")); got != first {
					t.Fatalf("work item HEAD = %s, want %s", got, first)
				}
			})
		}
	}
}

// A copy of a work item's worktree names that item's registration in the
// mirror. Sync must replace it and leave the item's HEAD and index alone.
func TestTrustedMainReplacesCopyOfWorkItem(t *testing.T) {
	f := newTrustedFixture(t)
	f.write("a.txt", "one\n")
	f.write("dir/b.txt", "bee\n")
	first := f.push("first")
	f.mustSync()
	item, err := f.layout.ensureWorktree(t.Context(), "1", first)
	if err != nil {
		t.Fatal(err)
	}
	gitDir := strings.TrimSpace(fixtureGit(t, item, "rev-parse", "--absolute-git-dir"))
	index, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatal(err)
	}

	if err := makeDirsWritable(f.trusted); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.trusted); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), "cp", "-a", item, f.trusted).CombinedOutput(); err != nil {
		t.Fatalf("copy: %v\n%s", err, out)
	}
	f.write("a.txt", "two\n")
	second := f.push("second")
	f.mustSync()

	if f.head() != second || f.content("a.txt") != "two\n" {
		t.Fatalf("trusted/main HEAD = %s, want %s", f.head(), second)
	}
	f.requireReadOnly()
	if got := strings.TrimSpace(fixtureGit(t, item, "rev-parse", "HEAD")); got != first {
		t.Fatalf("work item HEAD = %s, want %s", got, first)
	}
	if got, err := os.ReadFile(filepath.Join(gitDir, "index")); err != nil || string(got) != string(index) {
		t.Fatalf("work item index changed (error %v)", err)
	}
	if _, err := os.Stat(filepath.Join(gitDir, trustedSyncMarker)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("sync marker written into the work item's registration: %v", err)
	}
}
