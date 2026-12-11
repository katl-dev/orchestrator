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

// syncTrustedMain keeps trusted/main a read-only worktree at the commit the
// mirror's HEAD names, which clone --mirror sets to the target's default
// branch. The caller holds d.mu. A repeat is detected by the linked-mirror
// check in linkWorktree and by comparing the worktree's HEAD with the commit;
// the read-only pass sets modes already set, so a crash between checkout and
// that pass heals on the next one.
func (d *diskLayout) syncTrustedMain(ctx context.Context) error {
	commit, err := runGit(ctx, "--git-dir", d.mirror(), "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	dir := d.trustedMain()
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	created, err := d.linkWorktree(ctx, dir, commit)
	if err != nil {
		return err
	}
	if !created {
		head, err := runGit(ctx, "-C", dir, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if head != commit {
			// Checking out in place rewrites only what changed, which keeps a large tree cheap to move.
			if err := setWritable(dir, true); err != nil {
				return err
			}
			if _, err := runGit(ctx, "-C", dir, "checkout", "--force", "--detach", commit); err != nil {
				return err
			}
			if _, err := runGit(ctx, "-C", dir, "clean", "-ffdx"); err != nil {
				return err
			}
		}
	}
	return setWritable(dir, false)
}

// setWritable adds or clears the owner write bit on every file and directory
// under dir, keeping the other bits. It skips symlinks, because chmod follows
// them and a link in the target's tree can point outside it, and it changes
// no mode that already matches.
func setWritable(dir string, writable bool) error {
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
		want := mode &^ 0o222
		if writable {
			want = mode | 0o200
		}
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
		// Removing entries from a read-only directory fails.
		if err := setWritable(dir, true); err != nil {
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
