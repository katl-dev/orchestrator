package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

type diskLayout struct {
	root string
	mu   sync.Mutex
}

func pathComponent(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && name != "." && !strings.ContainsRune(name, 0)
}

func (d *diskLayout) roleDir(harness, role string) string {
	return filepath.Join(d.root, "roles", harness, role)
}

func (d *diskLayout) workDir(item string) string  { return filepath.Join(d.root, "work", "wi-"+item) }
func (d *diskLayout) worktree(item string) string { return filepath.Join(d.workDir(item), "src") }
func (d *diskLayout) reportsDir(item, attempt string) string {
	return filepath.Join(d.workDir(item), "reports", attempt)
}

func (d *diskLayout) mirror() string      { return filepath.Join(d.root, "mirror", "target.git") }
func (d *diskLayout) trustedMain() string { return filepath.Join(d.root, "trusted", "main") }
func (d *diskLayout) stateDB() string     { return filepath.Join(d.root, "state", "runner.db") }

type reportFiles struct {
	stdin, stream, log string
}

func (d *diskLayout) reports(item, attempt string) reportFiles {
	return reportPaths(d.reportsDir(item, attempt))
}

func reportPaths(dir string) reportFiles {
	return reportFiles{filepath.Join(dir, "stdin"), filepath.Join(dir, "stream"), filepath.Join(dir, "log")}
}

func (d *diskLayout) ensureMirror(ctx context.Context, remote string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	mirror := d.mirror()
	if _, err := os.Stat(mirror); err == nil {
		if _, err = runGit(ctx, "--git-dir", mirror, "fetch", "--prune", "origin"); err != nil {
			return err
		}
		return d.syncTrustedMain(ctx)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(mirror), 0o700); err != nil {
		return err
	}
	// The rename publishes a complete mirror. A later pass discards a partial clone.
	staging := mirror + ".partial"
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	if _, err := runGit(ctx, "clone", "--mirror", "--", remote, staging); err != nil {
		return err
	}
	if err := os.Rename(staging, mirror); err != nil {
		return err
	}
	return d.syncTrustedMain(ctx)
}

// trustedSyncMarker names the file in the worktree's git directory, under the
// mirror, that records the commit trusted/main was last fully synced to. It
// lives outside the read-only tree, and is removed before any step that
// rewrites the tree and written after the tree is read-only again, so an
// interrupted sync leaves no marker.
const trustedSyncMarker = "seter-trusted-sync"

// syncTrustedMain keeps trusted/main a read-only worktree at the commit the
// mirror's HEAD names, which clone --mirror sets to the target's default
// branch. The caller holds d.mu. A repeat is detected by the linked-mirror
// check in linkWorktree and by comparing the worktree's HEAD and the sync
// marker with the commit. A matching HEAD alone does not show that checkout
// finished, so a missing or stale marker forces a checkout of the commit
// again. The read-only pass sets modes already set, so every exit, a failed
// one included, leaves the tree read-only.
func (d *diskLayout) syncTrustedMain(ctx context.Context) error {
	commit, err := runGit(ctx, "--git-dir", d.mirror(), "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	dir := d.trustedMain()
	// Both entries are the runner's own. A symlink there would redirect git and
	// the permission walk to a tree that is not trusted/main, so it is unlinked,
	// never followed.
	parent := filepath.Dir(dir)
	if err := unlinkNonDir(parent); err != nil {
		return err
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	if err := unlinkNonDir(dir); err != nil {
		return err
	}
	created, err := d.linkWorktree(ctx, dir, commit)
	if err != nil {
		return errors.Join(err, makeReadOnly(dir))
	}
	gitDir, err := runGit(ctx, "-C", dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return errors.Join(err, makeReadOnly(dir))
	}
	marker := filepath.Join(gitDir, trustedSyncMarker)
	synced, _ := os.ReadFile(marker)
	head, err := runGit(ctx, "-C", dir, "rev-parse", "HEAD")
	if err != nil {
		return errors.Join(err, makeReadOnly(dir))
	}
	// A fresh worktree is complete when worktree add returns, and a synced one needs no work.
	if !created && (head != commit || string(synced) != commit) {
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
	return os.WriteFile(marker, []byte(commit), 0o600)
}

// unlinkNonDir removes path when it exists and is not a directory. Lstat and
// Remove both act on a symlink itself, not on what it points to.
func unlinkNonDir(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return nil
	}
	return os.Remove(path)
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
// already matches. A directory is changed before it is read.
func adjustModes(dir string, change func(fs.DirEntry, fs.FileMode) fs.FileMode) error {
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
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
		mode := info.Mode().Perm()
		want := change(entry, mode)
		if want == mode {
			return nil
		}
		return os.Chmod(path, want)
	})
}

func (d *diskLayout) ensureWorktree(ctx context.Context, item, commit string) (string, error) {
	if !pathComponent(item) {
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

// linkWorktree makes dir a detached worktree of the mirror. A directory
// already linked to the mirror is left as it is and reports created false.
// The caller holds d.mu.
func (d *diskLayout) linkWorktree(ctx context.Context, dir, commit string) (created bool, err error) {
	mirror := d.mirror()
	// A worktree already linked to this mirror belongs to its owner.
	if _, err := os.Lstat(dir); err == nil {
		commonDir, err := runGit(ctx, "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err == nil {
			common, commonErr := os.Stat(commonDir)
			bare, bareErr := os.Stat(mirror)
			if commonErr == nil && bareErr == nil && os.SameFile(common, bare) {
				return false, nil
			}
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		// Removing entries from a read-only directory fails. Files need no change: unlinking one needs only its directory.
		if err := makeDirsWritable(dir); err != nil {
			return false, err
		}
		if err := os.RemoveAll(dir); err != nil {
			return false, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	// Prune even when dir is absent. A crash after removing it can leave its registration behind.
	if _, err := runGit(ctx, "--git-dir", mirror, "worktree", "prune", "--expire", "now"); err != nil {
		return false, err
	}
	if _, err := runGit(ctx, "--git-dir", mirror, "worktree", "add", "--detach", "--", dir, commit); err != nil {
		return false, err
	}
	return true, nil
}

func runGit(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}
