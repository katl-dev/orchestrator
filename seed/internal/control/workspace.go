package control

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// workspace owns the seed's clone of the target repository: one bare mirror
// and one worktree per issue. Agents never run git; the seed commits and
// pushes for them.
type workspace struct {
	root string // state directory
	repo string // owner/name
	mu   sync.Mutex
}

func (w *workspace) mirror() string { return filepath.Join(w.root, "mirror.git") }

func (w *workspace) issueDir(n int) string {
	return filepath.Join(w.root, "work", fmt.Sprintf("issue-%d", n))
}

// git runs git with the maintainer's gh sign-in as the only credential and with
// hooks disabled, because worktrees hold agent-written files.
func (w *workspace) git(ctx context.Context, dir string, stdin []byte, args ...string) (string, error) {
	base := []string{
		"-c", "credential.helper=",
		"-c", "credential.helper=!gh auth git-credential",
		"-c", "core.hooksPath=/dev/null",
	}
	if dir != "" {
		base = append(base, "-C", dir)
	}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// sync creates the mirror if needed and fetches every branch into
// refs/remotes/origin.
func (w *workspace) sync(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := os.Stat(w.mirror()); os.IsNotExist(err) {
		url := "https://github.com/" + w.repo + ".git"
		if _, err := w.git(ctx, "", nil, "clone", "--bare", url, w.mirror()); err != nil {
			return err
		}
		if _, err := w.git(ctx, w.mirror(), nil, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
			return err
		}
	}
	_, err := w.git(ctx, w.mirror(), nil, "fetch", "--prune", "origin")
	return err
}

// checkout replaces the issue's worktree with a clean, detached one at rev.
// Starting from scratch each time keeps a stopped attempt's leftovers out of
// the next one.
func (w *workspace) checkout(ctx context.Context, n int, rev string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	dir := filepath.Join(w.issueDir(n), "src")
	if _, err := os.Stat(dir); err == nil {
		_, _ = w.git(ctx, w.mirror(), nil, "worktree", "remove", "--force", dir)
		if err := os.RemoveAll(dir); err != nil {
			return "", err
		}
	}
	if _, err := w.git(ctx, w.mirror(), nil, "worktree", "prune"); err != nil {
		return "", err
	}
	if _, err := w.git(ctx, w.mirror(), nil, "worktree", "add", "--detach", dir, rev); err != nil {
		return "", err
	}
	return dir, nil
}

// commit records every change in dir and returns the new commit, or "" when
// the worktree is unchanged.
func (w *workspace) commit(ctx context.Context, dir, message string) (string, error) {
	if _, err := w.git(ctx, dir, nil, "add", "-A"); err != nil {
		return "", err
	}
	if _, err := w.git(ctx, dir, nil, "diff", "--cached", "--quiet"); err == nil {
		return "", nil
	}
	if _, err := w.git(ctx, dir, []byte(message), "commit", "-q", "-F", "-"); err != nil {
		return "", err
	}
	return w.git(ctx, dir, nil, "rev-parse", "HEAD")
}

// push moves branch to HEAD only if it is still at expected ("" meaning it
// must not exist). A repeat after a lost response finds the branch already at
// HEAD and fails the lease, which the caller detects by comparing heads.
func (w *workspace) push(ctx context.Context, dir, branch, expected string) error {
	ref := "refs/heads/" + branch
	_, err := w.git(ctx, dir, nil, "push", "origin", "HEAD:"+ref, "--force-with-lease="+ref+":"+expected)
	return err
}

// remoteHead returns the commit branch points at on GitHub, or "" when the
// branch does not exist.
func (w *workspace) remoteHead(ctx context.Context, branch string) (string, error) {
	out, err := w.git(ctx, w.mirror(), nil, "ls-remote", "origin", "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	sha, _, _ := strings.Cut(out, "\t")
	return sha, nil
}

// diff returns the change from base to HEAD in dir.
func (w *workspace) diff(ctx context.Context, dir, base string) (string, error) {
	return w.git(ctx, dir, nil, "diff", base+"...HEAD")
}
