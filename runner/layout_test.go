package runner

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fixtureWritable records the tests that already have a cleanup making their
// temporary directories writable.
var fixtureWritable sync.Map

// The runner leaves trusted/main read-only. Make directories writable before
// the test removes its temporary root, even when the repo was copied.
func prepareFixtureCleanup(t *testing.T) {
	t.Helper()
	if _, seen := fixtureWritable.LoadOrStore(t, true); !seen {
		base := filepath.Dir(t.TempDir())
		t.Cleanup(func() {
			fixtureWritable.Delete(t)
			_ = makeDirsWritable(base)
		})
	}
}

// fixtureGit runs git for a fixture, with main as the default branch of what it
// creates.
func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	prepareFixtureCleanup(t)
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=init.defaultBranch", "GIT_CONFIG_VALUE_0=main",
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
	fixtureGit(t, parent, "init", "--bare", f.remote)
	fixtureGit(t, parent, "init", f.source)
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

	// A work item's worktree is its owner's: a sync leaves it, edits included, as it is.
	item, err := f.layout.ensureWorktree(t.Context(), "3", second)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item, "untracked.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item, "a.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.mustSync()
	again, err := f.layout.ensureWorktree(t.Context(), "3", second)
	if err != nil || again != item {
		t.Fatalf("work item path = %q, want %q (error %v)", again, item, err)
	}
	for name, want := range map[string]string{"untracked.txt": "mine\n", "a.txt": "edited\n"} {
		if got, err := os.ReadFile(filepath.Join(item, name)); err != nil || string(got) != want {
			t.Fatalf("work item %s = %q (error %v), want %q", name, got, err, want)
		}
	}
	if got := strings.TrimSpace(fixtureGit(t, item, "rev-parse", "HEAD")); got != second {
		t.Fatalf("work item HEAD = %s, want %s", got, second)
	}
}

func TestWorkItemCheckoutRecoversInterruptedCreation(t *testing.T) {
	f := newTrustedFixture(t)
	f.write("a.txt", "one\n")
	f.write("b.txt", "two\n")
	commit := f.push("first")
	f.mustSync()
	ctx := t.Context()
	dir, err := f.layout.ensureWorktree(ctx, "1", commit)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "a.txt")
	gitDir := strings.TrimSpace(fixtureGit(t, dir, "rev-parse", "--absolute-git-dir"))
	// Leave HEAD at commit, as it would be if Git stopped during checkout.
	for _, path := range []string{file, filepath.Join(gitDir, "index")} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(gitDir, "index.lock"), "")
	writeTestFile(t, filepath.Join(gitDir, "locked"), "initializing")

	again, err := f.layout.ensureWorktree(ctx, "1", commit)
	if err != nil || again != dir {
		t.Fatalf("work item path = %q, want %q (error %v)", again, dir, err)
	}
	if head := strings.TrimSpace(fixtureGit(t, again, "rev-parse", "HEAD")); head != commit {
		t.Fatalf("work item HEAD = %s, want %s", head, commit)
	}
	if got := readTestFile(t, file); got != "one\n" {
		t.Fatalf("restored file = %q, want %q", got, "one\n")
	}
	if got := fixtureGit(t, again, "status", "--porcelain"); got != "" {
		t.Fatalf("recreated checkout is dirty: %s", got)
	}
	gitDir = strings.TrimSpace(fixtureGit(t, again, "rev-parse", "--absolute-git-dir"))
	assertRemovalAbsent(t, filepath.Join(gitDir, "index.lock"))
	assertRemovalAbsent(t, filepath.Join(gitDir, "locked"))
}

func TestWorkItemCheckoutKeepsLocalEdits(t *testing.T) {
	f := newTrustedFixture(t)
	f.write("a.txt", "one\n")
	f.write("b.txt", "two\n")
	commit := f.push("first")
	f.mustSync()
	ctx := t.Context()
	dir, err := f.layout.ensureWorktree(ctx, "1", commit)
	if err != nil {
		t.Fatal(err)
	}
	edits := map[string]string{"a.txt": "edited\n", "untracked.txt": "mine\n"}
	for name, content := range edits {
		writeTestFile(t, filepath.Join(dir, name), content)
	}
	deleted := filepath.Join(dir, "b.txt")
	if err := os.Remove(deleted); err != nil {
		t.Fatal(err)
	}
	gitDir := strings.TrimSpace(fixtureGit(t, dir, "rev-parse", "--absolute-git-dir"))
	writeTestFile(t, filepath.Join(gitDir, "index.lock"), "")

	again, err := f.layout.ensureWorktree(ctx, "1", commit)
	if err != nil || again != dir {
		t.Fatalf("work item path = %q, want %q (error %v)", again, dir, err)
	}
	for name, want := range edits {
		if got := readTestFile(t, filepath.Join(again, name)); got != want {
			t.Fatalf("work item %s = %q, want %q", name, got, want)
		}
	}
	assertRemovalAbsent(t, deleted)
}

// Finishing an interrupted checkout in place gets stuck on the index lock.
// Pruning alone leaves the locked registration in place. Recreating a complete
// checkout would disturb its readers.
func TestReviewCheckoutRecoversInterruptedCreation(t *testing.T) {
	f := newTrustedFixture(t)
	f.write("a.txt", "one\n")
	commit := f.push("first")
	f.mustSync()
	dir := f.layout.reviewCheckout("item-1", commit)
	ctx := t.Context()
	if err := f.layout.ensureReviewCheckout(ctx, dir, commit); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "a.txt")
	gitDir := strings.TrimSpace(fixtureGit(t, dir, "rev-parse", "--absolute-git-dir"))
	if err := makeDirsWritable(dir); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, filepath.Join(gitDir, trustedSyncMarker)} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(gitDir, "index.lock"), "")
	writeTestFile(t, filepath.Join(gitDir, "locked"), "initializing")
	if err := f.layout.ensureReviewCheckout(ctx, dir, commit); err != nil {
		t.Fatal(err)
	}
	gitDir = strings.TrimSpace(fixtureGit(t, dir, "rev-parse", "--absolute-git-dir"))
	assertRemovalAbsent(t, filepath.Join(gitDir, "index.lock"))
	assertRemovalAbsent(t, filepath.Join(gitDir, "locked"))
	marker := filepath.Join(gitDir, trustedSyncMarker)
	if readTestFile(t, file) != "one\n" || readTestFile(t, marker) != commit {
		t.Fatal("recreated checkout lacks the file or completion marker")
	}
	if got := fixtureGit(t, dir, "status", "--porcelain", "--untracked-files=all"); got != "" {
		t.Fatalf("recreated checkout is dirty: %s", got)
	}
	sentinel := time.Unix(1_000_000, 0)
	paths := []string{file, filepath.Join(dir, ".git"), dir, marker, filepath.Join(gitDir, "HEAD")}
	for _, path := range paths {
		if err := os.Chtimes(path, sentinel, sentinel); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.layout.ensureReviewCheckout(ctx, dir, commit); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(sentinel) {
			t.Errorf("repeat changed the modification time of %s", path)
		}
		if (path == file || path == dir) && info.Mode().Perm()&0o222 != 0 {
			t.Errorf("review checkout path is writable: %s", path)
		}
	}
}

// An invalid trusted/main, read-only like the real one, is replaced.
func TestTrustedMainReplacesReadOnlyDirectory(t *testing.T) {
	f := newTrustedFixture(t)
	f.write("a.txt", "one\n")
	f.write("dir/b.txt", "bee\n")
	f.push("first")
	f.mustSync()

	// The mirror still registers the worktree that the plain directory replaces.
	if err := f.layout.remove(f.trusted); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f.trusted, "stray"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(f.trusted, "stray"), f.trusted} {
		if err := os.Chmod(path, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	f.write("a.txt", "two\n")
	commit := f.push("second")
	f.mustSync()
	if f.head() != commit || f.content("a.txt") != "two\n" {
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

func TestFetchRetryStopsWhenTheContextEnds(t *testing.T) {
	r, _, repo := prepareFixture(t)
	breakRemote(t, repo)
	ctx, cancel := context.WithCancel(t.Context())
	waits := 0
	r.layout.retryWait = func(ctx context.Context, _ time.Duration) error {
		waits++
		cancel()
		return ctx.Err()
	}
	err := r.layout.ensureMirror(ctx, repo.remote)
	if err == nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "git fetch") {
		t.Fatalf("ensureMirror = %v, want the fetch failure joined with the cancellation", err)
	}
	if waits != 1 {
		t.Fatalf("waited %d times, want once", waits)
	}
}

func TestCloneRetrySucceedsOnceTheRemoteExists(t *testing.T) {
	repo := newRepo(t, false)
	restore := breakRemote(t, repo)
	layout := diskLayout{root: t.TempDir()}
	waits := 0
	layout.retryWait = func(context.Context, time.Duration) error {
		if waits++; waits == 1 {
			// A failed clone can leave a nonempty staging directory behind.
			leftover := filepath.Join(layout.mirror()+".partial", "objects")
			if err := os.MkdirAll(leftover, 0o700); err != nil {
				t.Fatal(err)
			}
			restore()
		}
		return nil
	}
	if err := layout.ensureMirror(t.Context(), repo.remote); err != nil {
		t.Fatal(err)
	}
	if waits != 1 {
		t.Fatalf("waited %d times, want once", waits)
	}
}

func TestCloneRetryDoesNotStartAfterTheContextEnds(t *testing.T) {
	repo := newRepo(t, false)
	breakRemote(t, repo)
	layout := diskLayout{root: t.TempDir()}
	ctx, cancel := context.WithCancel(t.Context())
	// The wait returns normally although the context ended, as a timer that
	// fires together with the deadline does.
	layout.retryWait = func(context.Context, time.Duration) error {
		if err := os.MkdirAll(filepath.Join(layout.mirror()+".partial", "objects"), 0o700); err != nil {
			t.Fatal(err)
		}
		cancel()
		return nil
	}
	err := layout.ensureMirror(ctx, repo.remote)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "git clone") {
		t.Fatalf("ensureMirror = %v, want git's failure joined with the cancellation", err)
	}
	if _, statErr := os.Stat(filepath.Join(layout.mirror()+".partial", "objects")); statErr != nil {
		t.Fatalf("the staging directory was touched after the context ended: %v", statErr)
	}
}

func TestEnsureMirrorStopsWaitingForTheLockAtTheDeadline(t *testing.T) {
	d := &diskLayout{root: t.TempDir()}
	d.mu.Lock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := d.ensureMirror(ctx, "unused"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ensureMirror with the lock held = %v, want the deadline", err)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("ensureMirror waited %s for the lock", waited)
	}
	// The abandoned wait must not keep the lock once its holder lets go.
	d.mu.Unlock()
	again, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	unlock, err := d.lock(again)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}
