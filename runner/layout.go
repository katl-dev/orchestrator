package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/internal/filelock"
	"github.com/katl-dev/orchestrator/internal/pathname"
)

type diskLayout struct {
	root string
	// cacheRoot holds one shared cache per environment identity. It is "" when
	// the runner has none, so every work item starts with an empty cache.
	cacheRoot string
	// runtimeRoot is the runner's private directory under XDG_RUNTIME_DIR.
	runtimeRoot string
	unshare     string
	hostPath    []string
	walk        []string
	// cloneFile shares src's data with dst. It is nil in production, which
	// uses a reflink; a test sets it for a file system without one.
	cloneFile    func(dst, src *os.File) error
	mu           sync.Mutex
	trustedUsers int // Guards the checkout from moving during host commands.
	removal      removalState
	// Tests can inject the host mount table or an unlink failure.
	mountinfo func() (string, error)
	unlink    func(string) error
	// retryWait waits d between tries of a mirror fetch and returns the
	// context's error when that ends first. Nil waits on a timer; tests replace it.
	retryWait func(ctx context.Context, d time.Duration) error
}

func (d *diskLayout) roleDir(harness, role string) string {
	return filepath.Join(d.root, "roles", harness, role)
}

const workItemPrefix = "wi-"

func (d *diskLayout) workRoot() string   { return filepath.Join(d.root, "work") }
func (d *diskLayout) reviewRoot() string { return filepath.Join(d.root, "review") }
func (d *diskLayout) worldRoot() string  { return filepath.Join(d.root, "vm") }

func (d *diskLayout) reviewCheckout(item, commit string) string {
	return filepath.Join(d.reviewRoot(), item+"-"+commit)
}

func parseReviewCheckout(name string) (item, commit string, ok bool) {
	i := strings.LastIndexByte(name, '-')
	if i < 0 || !pathname.ValidComponent(name[:i]) || !gitdiff.IsObjectID(name[i+1:]) {
		return "", "", false
	}
	return name[:i], name[i+1:], true
}

func (d *diskLayout) reviewCheckouts(item string) ([]string, error) {
	entries, err := readOwnerDirectory(d.reviewRoot())
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if owner, commit, ok := parseReviewCheckout(entry.Name()); entry.IsDir() && ok && owner == item {
			paths = append(paths, d.reviewCheckout(item, commit))
		}
	}
	return paths, nil
}

func (d *diskLayout) worldDir(id string) string {
	return filepath.Join(d.worldRoot(), id)
}

func (d *diskLayout) workDir(item string) string {
	return filepath.Join(d.workRoot(), workItemPrefix+item)
}

func (d *diskLayout) worktree(item string) string { return filepath.Join(d.workDir(item), "src") }
func (d *diskLayout) homeDir(item string) string  { return filepath.Join(d.workDir(item), "home") }
func (d *diskLayout) reportsDir(item, attempt string) string {
	return filepath.Join(d.workDir(item), "reports", attempt)
}

func (d *diskLayout) docsDir(item, attempt string) string {
	return filepath.Join(d.workDir(item), "docs", attempt)
}

func (d *diskLayout) worldReportsDir(item, attempt string) string {
	return filepath.Join(d.reportsDir(item, attempt), "world")
}

func (d *diskLayout) worldUploadDir(item, attempt string) string {
	return filepath.Join(d.reportsDir(item, attempt), "world-upload")
}

func (d *diskLayout) mirror() string      { return filepath.Join(d.root, "mirror", "target.git") }
func (d *diskLayout) trustedMain() string { return filepath.Join(d.root, "trusted", "main") }
func (d *diskLayout) trustedHome() string { return filepath.Join(d.root, "trusted", "home") }
func (d *diskLayout) stateDB() string     { return filepath.Join(d.root, "state", "runner.db") }
func (d *diskLayout) hostRuntimes() string {
	return filepath.Join(d.runtimeRoot, "host")
}

func (d *diskLayout) hostRuntime(name string) string {
	return filepath.Join(d.hostRuntimes(), name)
}

// readOwnerDirectory lists a runner-owned root by path alone. A missing root
// is empty, and a root that is not a real directory (including a symlink) is
// an error. Entries returned alongside a read error are left to the caller.
func readOwnerDirectory(path string) ([]fs.DirEntry, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", path)
	}
	return os.ReadDir(path)
}

// acquireRuntimeLock protects the units shared by all runners of this user.
func (d *diskLayout) acquireRuntimeLock() (*os.File, error) {
	if err := os.MkdirAll(d.runtimeRoot, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(d.runtimeRoot, "lock")
	f, err := filelock.Acquire(path)
	if err != nil {
		if errors.Is(err, filelock.ErrHeld) {
			return nil, fmt.Errorf("runner lock %s: another runner of this user is running: %w", path, err)
		}
		return nil, fmt.Errorf("lock runner runtime: %w", err)
	}
	return f, nil
}

func (d *diskLayout) servicesDir(attempt string) string {
	return filepath.Join(d.root, "services", attempt)
}

type reportFiles struct {
	stdin, stream, log string
}

func (d *diskLayout) reports(item, attempt string) reportFiles {
	return reportPaths(d.reportsDir(item, attempt))
}

func reportPaths(dir string) reportFiles {
	return reportFiles{filepath.Join(dir, "stdin"), filepath.Join(dir, "stream"), filepath.Join(dir, "log")}
}

// lock takes d.mu unless ctx ends first, so a caller with a deadline does not
// outwait the holder of the lock. A lock acquired after ctx ended is released.
//
// Deliberate duplication: kindling/internal/control/gitws/workspace.go's
// Workspace.LockMirror also supports cancellable mirror waits. Share a lock
// when both workspaces can use the same locking representation and lifecycle.
func (d *diskLayout) lock(ctx context.Context) (unlock func(), err error) {
	acquired := make(chan struct{})
	go func() {
		d.mu.Lock()
		close(acquired)
	}()
	select {
	case <-acquired:
		return d.mu.Unlock, nil
	case <-ctx.Done():
		go func() {
			<-acquired
			d.mu.Unlock()
		}()
		return nil, ctx.Err()
	}
}

func (d *diskLayout) ensureMirror(ctx context.Context, remote string) error {
	return d.refreshMirror(ctx, remote, true)
}

func (d *diskLayout) refreshMirror(ctx context.Context, remote string, syncTrusted bool) error {
	unlock, err := d.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	mirror := d.mirror()
	if _, err := os.Stat(mirror); err == nil {
		if err = d.retryFetch(ctx, func() error {
			_, err := runGit(ctx, "--git-dir", mirror, "fetch", "--prune", "origin")
			// The git wrapper names the leading option, so name the command here.
			if err != nil {
				return fmt.Errorf("git fetch --prune origin: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
		if syncTrusted {
			return d.syncTrustedMain(ctx)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(mirror), 0o700); err != nil {
		return err
	}
	// The rename publishes a complete mirror. A later pass discards a partial clone.
	staging := mirror + ".partial"
	if err := d.retryFetch(ctx, func() error {
		if err := d.remove(staging); err != nil {
			return err
		}
		_, err := runGit(ctx, "clone", "--mirror", "--", remote, staging)
		return err
	}); err != nil {
		return err
	}
	if err := os.Rename(staging, mirror); err != nil {
		return err
	}
	if syncTrusted {
		return d.syncTrustedMain(ctx)
	}
	return nil
}

// trustedSyncMarker names the file in the worktree's git directory, under the
// mirror, that records the last fully synced commit of a read-only worktree.
// It lives outside the tree. The runner removes it before rewriting the tree
// and writes it after the tree is read-only again, so an interrupted sync
// leaves no marker.
const trustedSyncMarker = "seter-trusted-sync"

// syncTrustedMain keeps trusted/main a read-only worktree at the commit the
// mirror's HEAD names, which clone --mirror sets to the target's default
// branch. The caller holds d.mu. A repeat is detected when linkWorktree
// keeps a linked checkout whose creation finished and both its HEAD and
// its sync marker match the commit.
func (d *diskLayout) syncTrustedMain(ctx context.Context) error {
	if d.trustedUsers != 0 {
		return nil
	}
	commit, err := runGit(ctx, "--git-dir", d.mirror(), "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	return d.syncReadOnlyCheckout(ctx, d.trustedMain(), commit)
}

// ensureReviewCheckout reuses a sealed checkout untouched. An incomplete
// checkout can have a stale index.lock, so discard it before trying again.
func (d *diskLayout) ensureReviewCheckout(ctx context.Context, dir, commit string) error {
	unlock, err := d.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if !d.removalPending(dir) && d.linkedToMirror(ctx, dir) {
		if _, synced, err := readOnlyCheckoutSync(ctx, dir, commit); err == nil && synced {
			return nil
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.remove(dir); err != nil {
		return err
	}
	return d.syncReadOnlyCheckout(ctx, dir, commit)
}

// syncReadOnlyCheckout publishes the marker only after the checkout is
// complete and read-only. The caller holds d.mu.
func (d *diskLayout) syncReadOnlyCheckout(ctx context.Context, dir, commit string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	created, err := d.linkWorktree(ctx, dir, commit)
	if err != nil {
		return errors.Join(err, makeReadOnly(dir))
	}
	marker, synced, err := readOnlyCheckoutSync(ctx, dir, commit)
	if err != nil {
		return errors.Join(err, makeReadOnly(dir))
	}
	// A fresh worktree is complete when worktree add returns, and a synced one needs no work.
	checkedOut := !created && !synced
	if checkedOut {
		if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return errors.Join(err, makeReadOnly(dir))
		}
		// Checking out in place rewrites only what changed, which keeps a large tree cheap to move.
		// Git replaces files by unlinking them, so only directories need to be writable.
		err := makeDirsWritable(dir)
		if err == nil {
			_, err = runGit(ctx, "-C", dir, "checkout", "--force", "--detach", commit)
		}
		if err == nil {
			_, err = runGit(ctx, "-C", dir, "clean", "-ffdx")
		}
		if err != nil {
			return errors.Join(err, makeReadOnly(dir))
		}
	}
	if err := makeReadOnly(dir); err != nil {
		return err
	}
	// A marker that already names the commit stays untouched, so a repeat writes nothing.
	if !created && !checkedOut {
		return nil
	}
	return os.WriteFile(marker, []byte(commit), 0o600)
}

func readOnlyCheckoutSync(ctx context.Context, dir, commit string) (marker string, synced bool, err error) {
	gitDir, err := runGit(ctx, "-C", dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", false, err
	}
	marker = filepath.Join(gitDir, trustedSyncMarker)
	recorded, _ := os.ReadFile(marker)
	head, err := runGit(ctx, "-C", dir, "rev-parse", "HEAD")
	return marker, head == commit && string(recorded) == commit, err
}

// useTrustedMain pins the checkout while its shell and tooling are in use.
// Fetch and preparation may continue. The next sync after release moves it.
func (d *diskLayout) useTrustedMain(ctx context.Context) (string, func(), error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return "", nil, err
	}
	defer unlock()
	if err := d.syncTrustedMain(ctx); err != nil {
		return "", nil, err
	}
	head, err := runGit(ctx, "-C", d.trustedMain(), "rev-parse", "HEAD")
	if err != nil {
		return "", nil, err
	}
	d.trustedUsers++
	return head, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.trustedUsers--
	}, nil
}

// makeReadOnly clears the write bits on every file and directory under dir.
func makeReadOnly(dir string) error {
	return adjustModes(dir, func(_ fs.DirEntry, mode fs.FileMode) fs.FileMode { return mode &^ 0o222 })
}

// makeDirsWritable gives the owner write access to every directory under dir.
// It leaves files alone: removing or replacing a file needs only its
// directory, and a file can be a hard link to something outside the tree.
func makeDirsWritable(dir string) error {
	return adjustModes(dir, func(entry fs.DirEntry, mode fs.FileMode) fs.FileMode {
		if entry.IsDir() {
			return mode | 0o200
		}
		return mode
	})
}

// adjustModes rewrites the permission bits of every file and directory under
// dir, keeping the others. It skips symlinks, because chmod follows them and a
// link in the target's tree can point outside it, and it changes no mode that
// already matches. A directory is changed before it is read. An entry that
// fails does not stop the walk, so as much as possible is changed; the errors
// are returned together.
func adjustModes(dir string, change func(fs.DirEntry, fs.FileMode) fs.FileMode) error {
	var errs []error
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		mode := info.Mode().Perm()
		if want := change(entry, mode); want != mode {
			if err := os.Chmod(path, want); err != nil {
				errs = append(errs, err)
			}
		}
		return nil
	})
	return errors.Join(errs...)
}

func (d *diskLayout) ensureWorktree(ctx context.Context, item, commit string) (string, error) {
	if !pathname.ValidComponent(item) {
		return "", fmt.Errorf("invalid work item component %q", item)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	src := d.worktree(item)
	if _, err := d.linkWorktree(ctx, src, commit); err != nil {
		return "", err
	}
	return src, nil
}

// linkWorktree makes dir a detached worktree of the mirror at commit. A
// directory already linked to the mirror is left as it is and reports created
// false if its creation finished. The caller holds d.mu.
func (d *diskLayout) linkWorktree(ctx context.Context, dir, commit string) (created bool, err error) {
	mirror := d.mirror()
	if _, err := os.Lstat(dir); err == nil {
		var complete bool
		if d.linkedToMirror(ctx, dir) {
			complete, err = d.worktreeCreationFinished(ctx, dir)
			if err != nil {
				return false, err
			}
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if complete {
			return false, nil
		}
		if err := d.remove(dir); err != nil {
			return false, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	// Prune even when dir is absent. A crash after removing it can leave its registration behind.
	if err := d.pruneWorktrees(ctx); err != nil {
		return false, err
	}
	// An interrupted add can leave a locked registration that prune skips.
	// Git needs --force twice to replace it when the checkout directory is missing.
	if _, err := runGit(ctx, "--git-dir", mirror, "worktree", "add", "--detach", "--force", "--force", "--", dir, commit); err != nil {
		return false, err
	}
	return true, nil
}

// worktreeCreationFinished checks Git's lock for a worktree linked to the
// mirror. Git writes locked before checking out files and removes it when the
// add finishes. The runner never passes --lock, so a finished add has no lock.
func (d *diskLayout) worktreeCreationFinished(ctx context.Context, dir string) (bool, error) {
	gitDir, err := runGit(ctx, "-C", dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return false, err
	}
	_, err = os.Lstat(filepath.Join(gitDir, "locked"))
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	return false, err
}

// pruneWorktrees forgets registrations whose checkouts are gone. Repeating it
// leaves live worktrees alone. The caller holds d.mu.
func (d *diskLayout) pruneWorktrees(ctx context.Context) error {
	_, err := runGit(ctx, "--git-dir", d.mirror(), "worktree", "prune", "--expire", "now")
	return err
}

// linkedToMirror reports whether dir is a worktree of the mirror: its git
// common directory is the mirror. Any failure to tell counts as not linked.
func (d *diskLayout) linkedToMirror(ctx context.Context, dir string) bool {
	common, err := runGit(ctx, "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return false
	}
	commonInfo, commonErr := os.Stat(common)
	mirrorInfo, mirrorErr := os.Stat(d.mirror())
	return commonErr == nil && mirrorErr == nil && os.SameFile(commonInfo, mirrorInfo)
}

// gitWaitDelay bounds how long a git command may hold the runner after its
// context ends: a child that outlives it, or one that keeps the output pipes
// open, is abandoned.
var gitWaitDelay = 5 * time.Second

func runGit(ctx context.Context, args ...string) (string, error) {
	return runGitEnv(ctx, nil, args...)
}

// temporaryGitIndex keeps Git's transient metadata outside mounted work paths.
func (d *diskLayout) temporaryGitIndex() ([]string, func(), error) {
	if err := os.MkdirAll(d.envTemp(), 0o700); err != nil {
		return nil, nil, err
	}
	dir, err := os.MkdirTemp(d.envTemp(), ".index-")
	if err != nil {
		return nil, nil, err
	}
	env := append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
	return env, func() { d.cleanup(dir) }, nil
}

// runGitEnv runs Git with the supplied environment, or inherits it if env is nil.
// Every command gets the runner's committer identity for reflog writes.
// Git runs in its own process group so that the end of ctx takes down the
// transport helpers it started, which would otherwise keep the pipes open.
func runGitEnv(ctx context.Context, env []string, args ...string) (string, error) {
	return runGitInput(ctx, env, nil, args...)
}

func runGitInput(ctx context.Context, env []string, input io.Reader, args ...string) (string, error) {
	out, err := runGitRawInput(ctx, env, input, args...)
	return strings.TrimSpace(string(out)), err
}

// runGitRawInput preserves binary output and protocol delimiters.
func runGitRawInput(ctx context.Context, env []string, input io.Reader, args ...string) ([]byte, error) {
	var output bytes.Buffer
	if err := runGitOutput(ctx, env, input, &output, args...); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

// runGitOutput streams stdout to the caller while preserving cancellation of
// Git and its children, including helpers that hold an output pipe open.
// It supplies the runner's committer identity because a reflog entry needs one
// and Git otherwise derives it from the host name through DNS.
func runGitOutput(ctx context.Context, env []string, input io.Reader, output io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Stdin, cmd.Stdout = input, output
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = slices.Concat(env, []string{
		"GIT_COMMITTER_NAME=" + runnerCommitName,
		"GIT_COMMITTER_EMAIL=" + runnerCommitEmail,
	})
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = gitWaitDelay
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (d *diskLayout) cacheDir(item string) string { return filepath.Join(d.workDir(item), "cache") }
func (d *diskLayout) scratchDir(item, attempt string) string {
	return filepath.Join(d.workDir(item), "tmp", attempt)
}

// outDir is the attempt's /out. The runner's own stdin, stream and log files
// stay beside it, out of the sandbox.
func (d *diskLayout) outDir(item, attempt string) string {
	return filepath.Join(d.reportsDir(item, attempt), "out")
}
func (d *diskLayout) etcDir() string { return filepath.Join(d.root, "sandbox-etc") }

// signIns is the one sign-in directory of a harness, shared by its attempts.
func (d *diskLayout) signIns(harness string) string {
	return filepath.Join(d.root, "signin", harness)
}

// envProfile is the Nix profile that roots the environment realised for a tree.
func (d *diskLayout) envProfile(tree string) string { return filepath.Join(d.root, "env", tree) }
func (d *diskLayout) envTemp() string               { return filepath.Join(d.root, "env") }

const (
	fetchTries     = 5
	fetchFirstWait = 2 * time.Second
	fetchMaxWait   = 30 * time.Second
)

// retryFetch runs a step that reaches the remote until it succeeds, using at
// most fetchTries tries with capped exponential backoff and jitter between
// them, and stops when ctx is done or its deadline falls before the next try.
// Git exits 128 for network and configuration failures alike, so no error is
// classified: every failure is retried. It returns the last error, joined with
// ctx's error when that ended the retries. A repeat is safe: a fetch is
// idempotent, and each clone try removes the previous try's .partial first.
// The caller holds d.mu, so other Prepares wait for the same remote while this
// waits, for at most about fetchMaxWait between tries.
func (d *diskLayout) retryFetch(ctx context.Context, try func() error) error {
	wait := fetchFirstWait
	var err error
	for attempt := 1; ; attempt++ {
		if err = try(); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		if attempt == fetchTries {
			return err
		}
		delay := jitter(wait)
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < delay {
			return errors.Join(err, context.DeadlineExceeded)
		}
		if werr := d.waitRetry(ctx, delay); werr != nil {
			return errors.Join(err, werr)
		}
		// The timer and the context can both be ready; an ended context starts nothing.
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		wait = min(wait*2, fetchMaxWait)
	}
}

func (d *diskLayout) waitRetry(ctx context.Context, delay time.Duration) error {
	if d.retryWait != nil {
		return d.retryWait(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
