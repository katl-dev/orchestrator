package runner

import (
	"context"
	"errors"
	"fmt"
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

func (d *diskLayout) mirror() string  { return filepath.Join(d.root, "mirror", "target.git") }
func (d *diskLayout) stateDB() string { return filepath.Join(d.root, "state", "runner.db") }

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
		_, err = runGit(ctx, "--git-dir", mirror, "fetch", "--prune", "origin")
		return err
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
	return os.Rename(staging, mirror)
}

func (d *diskLayout) ensureWorktree(ctx context.Context, item, commit string) (string, error) {
	if !pathComponent(item) {
		return "", fmt.Errorf("invalid work item component %q", item)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	src, mirror := d.worktree(item), d.mirror()
	// A worktree already linked to this mirror belongs to the work item.
	if _, err := os.Lstat(src); err == nil {
		commonDir, err := runGit(ctx, "-C", src, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err == nil {
			common, commonErr := os.Stat(commonDir)
			bare, bareErr := os.Stat(mirror)
			if commonErr == nil && bareErr == nil && os.SameFile(common, bare) {
				return src, nil
			}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err := os.RemoveAll(src); err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// Prune even when src is absent. A crash after removing it can leave its registration behind.
	if _, err := runGit(ctx, "--git-dir", mirror, "worktree", "prune", "--expire", "now"); err != nil {
		return "", err
	}
	if _, err := runGit(ctx, "--git-dir", mirror, "worktree", "add", "--detach", "--", src, commit); err != nil {
		return "", err
	}
	return src, nil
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
