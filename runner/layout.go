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
	"time"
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
	return runGitEnv(ctx, nil, args...)
}

func runGitEnv(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = env
	cmd.WaitDelay = 5 * time.Second
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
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

// removeScratch deletes a scratch folder the unit's tools wrote. Trees copied
// from the Nix store hold directories without write permission, which
// os.RemoveAll cannot empty, so it restores owner access on directories first.
func removeScratch(dir string) error {
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if entry != nil && entry.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}
