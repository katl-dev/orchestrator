// Package gitws owns kindling's Git state: the bare mirror of the target
// repository, one worktree per issue and the refs that keep unpushed work.
// Agents never run git; kindling commits and pushes for them through this
// package. It decides how Git is run: the credential and identity, the mirror
// lock, disabled hooks and the fixed flags that keep output independent of
// repository configuration. It decides nothing about what a change holds, when
// it is made or what a role is shown, and it knows no issue state beyond the
// number that names a worktree.
package gitws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
	"github.com/katl-dev/orchestrator/target"
)

// Workspace is kindling's clone of the target repository: one bare mirror and
// one worktree per issue.
type Workspace struct {
	root  string // state directory
	repo  string // owner/name
	token func(context.Context) (string, error)
	ident github.Account

	mirrorOnce sync.Once
	mirrorBusy chan struct{}
}

// RepositoryDir is the number of the working directory that belongs to the
// repository and to no issue.
const RepositoryDir = -1

// New returns the workspace under root for repo (owner/name). token supplies
// the credential for each fetch and push.
func New(root, repo string, token func(context.Context) (string, error)) *Workspace {
	return &Workspace{root: root, repo: repo, token: token}
}

// SetIdentity names the account that authors and commits. Run sets it once,
// before the first commit.
func (w *Workspace) SetIdentity(account github.Account) { w.ident = account }

func (w *Workspace) Mirror() string { return filepath.Join(w.root, "mirror.git") }

// Deliberate duplication: runner/layout.go's diskLayout.lock also supports
// cancellable mirror waits. Share a lock when both workspaces can use the same
// locking representation and lifecycle.
func (w *Workspace) LockMirror(ctx context.Context) (unlock func(), err error) {
	w.mirrorOnce.Do(func() { w.mirrorBusy = make(chan struct{}, 1) })
	select {
	case w.mirrorBusy <- struct{}{}:
		// Cancellation and availability can become ready together.
		if err := ctx.Err(); err != nil {
			<-w.mirrorBusy
			return nil, err
		}
		return func() { <-w.mirrorBusy }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (w *Workspace) IssueDir(n int) string {
	if n == RepositoryDir {
		return filepath.Join(w.root, "work", "spread-window")
	}
	return filepath.Join(w.root, "work", fmt.Sprintf("issue-%d", n))
}

// Head bounds the local lookup during both drain and job admission.
func (w *Workspace) Head(ctx context.Context, work string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return w.Git(ctx, work, nil, "rev-parse", "HEAD")
}

func (w *Workspace) CommitMessage(ctx context.Context, work, head string) (string, error) {
	return w.Git(ctx, work, nil, "log", "-1", "--format=%B", head)
}

// Git runs git with hooks disabled, because worktrees hold agent-written files.
func (w *Workspace) Git(ctx context.Context, dir string, stdin []byte, args ...string) (string, error) {
	out, err := w.GitRaw(ctx, dir, stdin, args...)
	return strings.TrimSpace(out), err
}

// GitRaw is git's output as written, without trimming.
func (w *Workspace) GitRaw(ctx context.Context, dir string, stdin []byte, args ...string) (string, error) {
	out, err := w.GitOutput(ctx, dir, "", stdin, args...)
	return string(out), err
}

func (w *Workspace) GitOutput(ctx context.Context, dir, index string, stdin []byte, args ...string) ([]byte, error) {
	cmd, err := w.gitCommand(ctx, dir, index, stdin, args...)
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

const (
	gitHubOrigin = "https://github.com"
	gitTokenEnv  = "KINDLING_GITHUB_TOKEN"
)

func (w *Workspace) gitCommand(ctx context.Context, dir, index string, stdin []byte, args ...string) (*exec.Cmd, error) {
	base := []string{"-c", "credential.helper=", "-c", "core.hooksPath=/dev/null"}
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, gitTokenEnv+"=")
	})
	env = append(env,
		"GIT_AUTHOR_NAME="+w.ident.Name(), "GIT_AUTHOR_EMAIL="+w.ident.Email(),
		"GIT_COMMITTER_NAME="+w.ident.Name(), "GIT_COMMITTER_EMAIL="+w.ident.Email(),
	)
	switch args[0] {
	case "clone", "fetch", "push":
		token, err := w.token(ctx)
		if err != nil {
			return nil, fmt.Errorf("git %s: get GitHub App token: %w", args[0], err)
		}
		const helper = `!f() { if [ "$1" = get ]; then printf 'username=x-access-token\npassword=%s\n' "$` + gitTokenEnv + `"; fi; }; f`
		base = append(base, "-c", "credential."+gitHubOrigin+".helper="+helper)
		env = append(env, gitTokenEnv+"="+token)
	}
	if dir != "" {
		base = append(base, "-C", dir)
	}
	// Git removes its lock files on SIGTERM.
	cmd := proc.TermCommand(ctx, "git", append(base, args...)...)
	cmd.Env = env
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	cmd.Stdin = bytes.NewReader(stdin)
	return cmd, nil
}

// Sync creates the mirror if needed and fetches every branch into
// refs/remotes/origin. It returns the context's error if the context ends
// while another fetch holds the mirror.
func (w *Workspace) Sync(ctx context.Context) error {
	unlock, err := w.LockMirror(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Stat(w.Mirror()); os.IsNotExist(err) {
		url := gitHubOrigin + "/" + w.repo + ".git"
		if _, err := w.Git(ctx, "", nil, "clone", "--bare", url, w.Mirror()); err != nil {
			return err
		}
		if _, err := w.Git(ctx, w.Mirror(), nil, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
			return err
		}
	}
	_, err = w.Git(ctx, w.Mirror(), nil, "fetch", "--prune", "origin")
	return err
}

// Checkout replaces the issue's worktree with a clean, detached one at rev.
// Delivery restores kept work separately, after establishing this base.
func (w *Workspace) Checkout(ctx context.Context, n int, rev string) (string, error) {
	return w.checkoutAt(ctx, w.IssueWorktree(n), rev)
}

func (w *Workspace) IssueWorktree(n int) string { return filepath.Join(w.IssueDir(n), "src") }

// CheckoutBase is checkout into a worktree of its own, so that evaluating the
// base's environment leaves the issue's worktree alone.
func (w *Workspace) CheckoutBase(ctx context.Context, n int, rev string) (string, error) {
	return w.checkoutAt(ctx, filepath.Join(w.IssueDir(n), "base"), rev)
}

func (w *Workspace) checkoutAt(ctx context.Context, dir, rev string) (string, error) {
	unlock, err := w.LockMirror(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	if _, err := os.Stat(dir); err == nil {
		_, _ = w.Git(ctx, w.Mirror(), nil, "worktree", "remove", "--force", dir)
		if err := os.RemoveAll(dir); err != nil {
			return "", err
		}
	}
	if _, err := w.Git(ctx, w.Mirror(), nil, "worktree", "prune"); err != nil {
		return "", err
	}
	if _, err := w.Git(ctx, w.Mirror(), nil, "worktree", "add", "--detach", dir, rev); err != nil {
		return "", err
	}
	return dir, nil
}

// Commit records every change in dir and returns the new commit, or "" when
// the worktree is unchanged.
func (w *Workspace) Commit(ctx context.Context, dir, message string) (string, error) {
	if err := w.stage(ctx, dir, ""); err != nil {
		return "", err
	}
	if _, err := w.Git(ctx, dir, nil, "diff", "--cached", "--quiet"); err == nil {
		return "", nil
	}
	return w.commitStaged(ctx, dir, message)
}

// CommitEmpty gives a draft-only answer a new head after commit has confirmed
// the worktree is unchanged. Delivery detects repeats by the exact pushed head.
func (w *Workspace) CommitEmpty(ctx context.Context, dir, message string) (string, error) {
	return w.commitStaged(ctx, dir, message, "--allow-empty")
}

func (w *Workspace) commitStaged(ctx context.Context, dir, message string, flags ...string) (string, error) {
	if _, err := w.Git(ctx, dir, []byte(message), append([]string{"commit", "-q", "-F", "-"}, flags...)...); err != nil {
		return "", err
	}
	return w.Head(ctx, dir)
}

// Uncommit keeps the index and edits. A repeat resets to the same parent.
func (w *Workspace) Uncommit(ctx context.Context, dir, commit string) error {
	_, err := w.Git(ctx, dir, nil, "reset", "--soft", commit+"^")
	return err
}

// Push moves branch to head only if it is still at expected ("" meaning it
// must not exist). A repeat after a lost response can be detected by comparing
// the remote head with head.
func (w *Workspace) Push(ctx context.Context, dir, branch, expected, head string) error {
	ref := "refs/heads/" + branch
	_, err := w.Git(ctx, dir, nil, "push", "origin", head+":"+ref, "--force-with-lease="+ref+":"+expected)
	return err
}

// Rebase replays dir's commits onto onto. It reports false, with dir back at
// its starting commit, when a commit does not apply cleanly.
func (w *Workspace) Rebase(ctx context.Context, dir, onto string) (bool, error) {
	if _, err := w.Git(ctx, dir, nil, "rebase", onto); err != nil {
		if _, aerr := w.Git(ctx, dir, nil, "rebase", "--abort"); aerr != nil {
			return false, fmt.Errorf("%w; abort: %w", err, aerr)
		}
		return false, nil
	}
	return true, nil
}

// Replay applies the whole change of commit, from its merge base with dir's
// HEAD, onto dir's worktree without committing, and returns the files left
// with conflict markers. One combined change gives the resolver one set of
// conflicts, where a rebase would stop once per commit.
func (w *Workspace) Replay(ctx context.Context, dir, commit string) ([]string, error) {
	_, mergeErr := w.Git(ctx, dir, nil, "merge", "--squash", commit)
	out, err := w.Git(ctx, dir, nil, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	conflicted := strings.Fields(out)
	if mergeErr != nil && len(conflicted) == 0 {
		return nil, mergeErr
	}
	return conflicted, nil
}

// ConflictMarkers returns "file:line" for each line in files, relative to dir,
// that is still a conflict marker.
func ConflictMarkers(dir string, files []string) ([]string, error) {
	var found []string
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if errors.Is(err, os.ErrNotExist) {
			continue // resolved by deleting the file
		} else if err != nil {
			return nil, err
		}
		for i, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "<<<<<<< ") || strings.HasPrefix(line, ">>>>>>> ") || line == "=======" || line == "<<<<<<<" || line == ">>>>>>>" {
				found = append(found, fmt.Sprintf("%s:%d", f, i+1))
			}
		}
	}
	return found, nil
}

// BranchChanges lists what head changes from its merge base with base.
func (w *Workspace) BranchChanges(ctx context.Context, base, head string, paths []string) ([]string, error) {
	common, err := w.Git(ctx, w.Mirror(), nil, "merge-base", base, head)
	if err != nil {
		return nil, err
	}
	return w.Changes(ctx, common, head, paths)
}

// Changes lists paths changed between two trees, including deletions and both
// paths of a rename.
func (w *Workspace) Changes(ctx context.Context, from, to string, paths []string) ([]string, error) {
	return gitdiff.Paths(func(args ...string) ([]byte, error) {
		return w.GitOutput(ctx, w.Mirror(), "", nil, args...)
	}, from, to, paths...)
}

// TreePathMatches applies the same pathspecs as Changes to a path in a
// pinned tree. Diffing from the empty tree gives Git the entire tree to match.
func (w *Workspace) TreePathMatches(ctx context.Context, tree, path string, pathspecs []string) (bool, error) {
	if len(pathspecs) == 0 {
		return false, nil
	}
	empty, err := w.Git(ctx, w.Mirror(), nil, "hash-object", "-t", "tree", "--stdin")
	if err != nil {
		return false, err
	}
	matched, err := w.Changes(ctx, empty, tree, pathspecs)
	return slices.Contains(matched, path), err
}

// ChangeID names the change rev makes against its merge base with base: the
// hash of that diff, byte for byte. Two revs with the same ID make the same
// change whatever they are based on, so it is the one definition of "the same
// change" for a rebase that kept the diff. A rev the mirror lacks has none.
func (w *Workspace) ChangeID(ctx context.Context, base, rev string) (string, error) {
	if !w.HasCommit(ctx, rev) {
		return "", fmt.Errorf("change of %s: not in the mirror", rev)
	}
	out, err := w.GitRaw(ctx, w.Mirror(), nil, "diff", "--no-color", "--no-ext-diff", "--binary", "--full-index", base+"..."+rev)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(out))
	return hex.EncodeToString(sum[:]), nil
}

// ChangedFrom lists added and modified paths in the worktree since its merge base.
func (w *Workspace) ChangedFrom(ctx context.Context, dir, base, pathspec string) ([]string, error) {
	common, err := w.Git(ctx, dir, nil, "merge-base", "HEAD", base)
	if err != nil {
		return nil, err
	}
	tracked, err := w.GitRaw(ctx, dir, nil, "diff", "--name-only", "-z", "--no-renames", "--diff-filter=AM", common, "--", pathspec)
	if err != nil {
		return nil, err
	}
	untracked, err := w.GitRaw(ctx, dir, nil, "ls-files", "-z", "--others", "--exclude-standard", "--", pathspec)
	if err != nil {
		return nil, err
	}
	paths := strings.FieldsFunc(tracked+untracked, func(r rune) bool { return r == 0 })
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

func (w *Workspace) Differs(ctx context.Context, from, to string, paths []string) (bool, error) {
	pathsChanged, err := w.BranchChanges(ctx, from, to, paths)
	return len(pathsChanged) > 0, err
}

// CommitWithTree finds the newest commit on ref's first-parent history with
// the given tree.
func (w *Workspace) CommitWithTree(ctx context.Context, ref, tree string) (string, error) {
	out, err := w.Git(ctx, w.Mirror(), nil, "log", "--first-parent", "--no-show-signature", "--format=%H %T", ref, "--")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(out, "\n") {
		commit, candidate, _ := strings.Cut(line, " ")
		if candidate == tree {
			return commit, nil
		}
	}
	return "", nil
}

// Touches compares a merged commit to its first parent on the receiving branch.
func (w *Workspace) Touches(ctx context.Context, commit string, paths []string) (bool, error) {
	args := append([]string{"diff", "--quiet", commit + "^", commit, "--"}, paths...)
	_, err := w.Git(ctx, w.Mirror(), nil, args...)
	if code, ok := GitExit(err); ok && code == 1 {
		return true, nil
	}
	return false, err
}

func (w *Workspace) Contains(ctx context.Context, dir, descendant, ancestor string) (bool, error) {
	_, err := w.Git(ctx, dir, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if code, ok := GitExit(err); ok && code == 1 {
		return false, nil
	}
	return err == nil, err
}

func GitExit(err error) (int, bool) {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), true
	}
	return 0, false
}

func (w *Workspace) HasCommit(ctx context.Context, rev string) bool {
	_, err := w.Git(ctx, w.Mirror(), nil, "cat-file", "-e", rev+"^{commit}")
	return err == nil
}

// Diff returns the change from base to HEAD in dir.
func (w *Workspace) Diff(ctx context.Context, dir, base string) (string, error) {
	return w.RevisionDiff(ctx, dir, base, "HEAD")
}

// RevisionDiff returns the read-only patch of a pinned head against its merge base.
func (w *Workspace) RevisionDiff(ctx context.Context, dir, base, head string) (string, error) {
	return w.Git(ctx, dir, nil, "diff", "--no-ext-diff", "--no-textconv", base+"..."+head)
}

// ChangesSince diffs prev and dir's HEAD with zero context, whatever their
// ancestry. After a rebase the diff also includes what the base gained.
// Renames appear as a deletion plus an addition.
// It fails when prev is no longer in the mirror.
//
// Deliberate duplication: jobs/review, jobs/scout and jobs/architecture
// each launch changes.patch with their own ancestry
// and error handling. Share that launch setup if a fourth job needs the patch
// or its name or format changes.
func (w *Workspace) ChangesSince(ctx context.Context, dir, prev string) (string, error) {
	return w.zeroDiff(ctx, dir, prev, "HEAD")
}

func (w *Workspace) zeroDiff(ctx context.Context, dir, from, to string) (string, error) {
	return gitdiff.Patch(func(args ...string) ([]byte, error) {
		return w.GitOutput(ctx, dir, "", nil, args...)
	}, from, to)
}

func (w *Workspace) stage(ctx context.Context, dir, index string) error {
	_, err := w.GitOutput(ctx, dir, index, nil, "add", "-A")
	return err
}

// Deliberate duplication: worktreeTree in runner/environment.go also snapshots
// a worktree with a temporary index. Share the Git sequence when both callers
// can use the same repository addressing and index lifecycle.
//
// WorktreeTree identifies the files a commit would include, including new files
// and deletions. Seed a private index from HEAD so even unresolved conflict
// stages in the worktree's real index survive taking the snapshot.
func (w *Workspace) WorktreeTree(ctx context.Context, dir string) (string, error) {
	temp, err := os.MkdirTemp("", "kindling-index-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(temp) }()
	index := filepath.Join(temp, "index")
	if _, err := w.GitOutput(ctx, dir, index, nil, "read-tree", "HEAD"); err != nil {
		return "", err
	}
	if err := w.stage(ctx, dir, index); err != nil {
		return "", err
	}
	out, err := w.GitOutput(ctx, dir, index, nil, "write-tree")
	return strings.TrimSpace(string(out)), err
}

// MaterializeTree reconstructs Git's bytes and modes in an empty directory,
// including files that export-ignore or checkout filters would omit or change.
func (w *Workspace) MaterializeTree(ctx context.Context, dir, tree, dest string) error {
	list, err := w.GitOutput(ctx, dir, "", nil, "ls-tree", "-rzt", tree)
	if err != nil {
		return err
	}
	type entry struct{ path, mode, oid string }
	var files []entry
	var objects strings.Builder
	for line := range strings.SplitSeq(strings.TrimSuffix(string(list), "\x00"), "\x00") {
		if line == "" {
			continue
		}
		metadata, name, ok := strings.Cut(line, "\t")
		fields := strings.Fields(metadata)
		if !ok || len(fields) != 3 || !filepath.IsLocal(name) || filepath.Clean(name) != name || name == "." {
			return fmt.Errorf("invalid Git tree entry %q", line)
		}
		path := filepath.Join(dest, name)
		switch fields[0] {
		case "040000", "160000": // Git records only the commit for a submodule.
			if err := os.Mkdir(path, 0o755); err != nil {
				return err
			}
		case "100644", "100755", "120000":
			files = append(files, entry{path, fields[0], fields[2]})
			objects.WriteString(fields[2] + "\n")
		default:
			return fmt.Errorf("unsupported Git tree mode %q for %q", fields[0], name)
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := w.gitCommand(ctx, dir, "", []byte(objects.String()), "cat-file", "--batch")
	if err != nil {
		return err
	}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	blobs := bufio.NewReader(pipe)
	for _, file := range files {
		if err := writeTreeBlob(blobs, file.oid, file.path, file.mode); err != nil {
			cancel()
			_ = cmd.Wait()
			return fmt.Errorf("materialize %s: %w", file.path, err)
		}
	}
	return cmd.Wait()
}

func writeTreeBlob(blobs *bufio.Reader, oid, path, mode string) error {
	line, err := blobs.ReadString('\n')
	if err != nil {
		return err
	}
	fields := strings.Fields(line)
	if len(fields) != 3 || fields[0] != oid || fields[1] != "blob" {
		return fmt.Errorf("unexpected Git blob header %q", line)
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		return fmt.Errorf("invalid Git blob size %q", fields[2])
	}
	if mode == "120000" {
		target, err := io.ReadAll(io.LimitReader(blobs, size))
		if err != nil {
			return err
		}
		if err := os.Symlink(string(target), path); err != nil {
			return err
		}
	} else {
		perm := os.FileMode(0o644)
		if mode == "100755" {
			perm = 0o755
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err != nil {
			return err
		}
		_, err = io.CopyN(f, blobs, size)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	if end, err := blobs.ReadByte(); err != nil || end != '\n' {
		return fmt.Errorf("missing Git blob terminator")
	}
	return nil
}

// keptRefTimeout stays below the control loop's hardStopGrace so a stalled
// pre-push write can return and the job can unwind before Run abandons it.
const keptRefTimeout = 5 * time.Second

func KeptRef(n int) string {
	return fmt.Sprintf("refs/kindling/kept/issue-%d", n)
}

func (w *Workspace) Keep(ctx context.Context, dir string, n int, parent string) error {
	tree, err := w.WorktreeTree(ctx, dir)
	if err != nil {
		return err
	}
	return w.KeepTree(ctx, dir, n, tree, parent)
}

func (w *Workspace) KeepTree(ctx context.Context, dir string, n int, tree, parent string) error {
	// The delivery may already have committed the tree. Restore diffs the
	// snapshot against its parent, so use the delivery's starting commit.
	commit, err := w.Git(ctx, dir, nil, "commit-tree", tree, "-p", parent, "-m", fmt.Sprintf("kindling kept state of issue %d", n))
	if err != nil {
		return err
	}
	return w.SetKept(ctx, n, commit)
}

func (w *Workspace) SetKept(ctx context.Context, n int, commit string) error {
	ctx, cancel := context.WithTimeout(ctx, keptRefTimeout)
	defer cancel()
	// Replacing the ref leaves one snapshot per issue, with the same parent
	// and tree on a repeat.
	_, err := w.Git(ctx, w.Mirror(), nil, "update-ref", KeptRef(n), commit)
	return err
}

func (w *Workspace) Restore(ctx context.Context, dir string, n int) (applied bool, patch string, err error) {
	ref := KeptRef(n)
	if _, err := w.Git(ctx, dir, nil, "show-ref", "--verify", "--quiet", ref); err != nil {
		if code, ok := GitExit(err); ok && code == 1 {
			return false, "", nil
		}
		return false, "", err
	}
	refs, err := w.Git(ctx, dir, nil, "rev-parse", "HEAD", ref+"^")
	if err != nil {
		return false, "", err
	}
	head, parent, _ := strings.Cut(refs, "\n")
	// Preserve the final newline and any whitespace that belongs to the patch.
	rawPatch, err := w.GitOutput(ctx, dir, "", nil, "diff", "--binary", "--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", parent, ref)
	patch = string(rawPatch)
	if err != nil || patch == "" {
		return false, "", err
	}
	dirty, err := w.Git(ctx, dir, nil, "status", "--porcelain")
	if err != nil {
		return false, "", err
	}
	if head != parent || dirty != "" {
		return false, patch, nil
	}
	// Apply only to the worktree. The index and HEAD stay at the starting point.
	if _, err := w.Git(ctx, dir, []byte(patch), "apply", "--whitespace=nowarn", "-"); err != nil {
		return false, patch, err
	}
	return true, "", nil
}

func (w *Workspace) Drop(ctx context.Context, n int) error {
	ctx, cancel := context.WithTimeout(ctx, keptRefTimeout)
	defer cancel()
	// Deleting a missing ref is also success.
	_, err := w.Git(ctx, w.Mirror(), nil, "update-ref", "-d", KeptRef(n))
	return err
}

// DropCommit drops the kept work only while it is commit. A missing ref, or
// one that names other work, is left as it is.
func (w *Workspace) DropCommit(ctx context.Context, n int, commit string) error {
	ctx, cancel := context.WithTimeout(ctx, keptRefTimeout)
	defer cancel()
	ref := KeptRef(n)
	got, err := w.Git(ctx, w.Mirror(), nil, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil || got == "" || got != commit {
		return err
	}
	_, err = w.Git(ctx, w.Mirror(), nil, "update-ref", "-d", ref, commit)
	return err
}

// Amend folds every uncommitted change in dir into its HEAD commit, keeping
// the message, and returns the resulting HEAD.
func (w *Workspace) Amend(ctx context.Context, dir string) (string, error) {
	if err := w.stage(ctx, dir, ""); err != nil {
		return "", err
	}
	if _, err := w.Git(ctx, dir, nil, "diff", "--cached", "--quiet"); err != nil {
		if _, err := w.Git(ctx, dir, nil, "commit", "-q", "--amend", "--no-edit"); err != nil {
			return "", err
		}
	}
	return w.Head(ctx, dir)
}

// Discard returns dir to its HEAD commit, dropping uncommitted changes and
// untracked files.
func (w *Workspace) Discard(ctx context.Context, dir string) error {
	if _, err := w.Git(ctx, dir, nil, "reset", "-q", "--hard"); err != nil {
		return err
	}
	_, err := w.Git(ctx, dir, nil, "clean", "-q", "-fd")
	return err
}

// AddedLines reads the new-side lines a -U0 diff adds. Context and deleted
// lines are not added, an omitted count is 1, and a count of 0, a pure
// deletion, adds none.
//
// Deliberate duplication: countChangedLines (called by Workspace.Added) also reads
// added lines from a patch. AddedLines keeps every location for validation.
// Parse locations and text together if a caller needs both results from the
// same patch.
func AddedLines(diff string) map[string]map[int]bool {
	added := map[string]map[int]bool{}
	for h := range gitdiff.Hunks(diff) {
		r := h.New
		if r.Path == "" {
			continue
		}
		if added[r.Path] == nil {
			added[r.Path] = map[int]bool{}
		}
		for i := range r.Lines {
			added[r.Path][r.Line+i] = true
		}
	}
	return added
}

// Deliberate duplication: AddedLines (called by Workspace.ChangeAdded) also
// reads added lines from a patch. countChangedLines uses the text to filter lines
// for the scout threshold. Parse locations and text together if a caller needs
// both results from the same patch.
func countChangedLines(diff string, paths, comments []string) int {
	total := 0
	for hunk := range gitdiff.Hunks(diff) {
		// Even literal pathspecs include descendants if a file becomes a
		// directory. Count only the paths selected by the architecture globs.
		if !slices.Contains(paths, hunk.New.Path) {
			continue
		}
		for _, line := range hunk.Lines {
			if !strings.HasPrefix(line, "+") {
				continue
			}
			if gitdiff.Substantive(line[1:], comments) {
				total++
			}
		}
	}
	return total
}

// Interdiff compares the change reviewed made against base with the change head
// makes, each from its merge base with base. It compares the changed lines
// only, without context, blob hashes or line numbers, which differ whenever the
// base moved, so it is empty when a rebase kept the change.
func (w *Workspace) Interdiff(ctx context.Context, dir, base, reviewed, head string) (string, error) {
	tmp, err := os.MkdirTemp("", "kindling-interdiff-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	for name, rev := range map[string]string{"reviewed.patch": reviewed, "current.patch": head} {
		patch, err := w.Git(ctx, dir, nil, "diff", "-U0", base+"..."+rev)
		if err != nil {
			return "", err
		}
		var kept []string
		for _, line := range strings.Split(gitdiff.WithoutHunkLocations(patch), "\n") {
			if !strings.HasPrefix(line, "index ") {
				kept = append(kept, line)
			}
		}
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(strings.Join(kept, "\n")+"\n"), 0o644); err != nil {
			return "", err
		}
	}
	cmd := proc.Command(ctx, "git", "diff", "--no-index", "--no-color", "reviewed.patch", "current.patch")
	cmd.Dir = tmp
	out, err := cmd.Output()
	if exitedWith(err, 1) {
		err = nil // the patches differ
	}
	return string(out), err
}

// Outside lists the paths in dir that differ from HEAD, untracked files
// included, and match none of patterns. Patterns are git globs, applied by git
// itself as exclusions so that they mean the same as self.paths do for
// changes. Empty patterns allow every path.
func (w *Workspace) Outside(ctx context.Context, dir string, patterns []string) ([]string, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	args := []string{"ls-files", "-z", "--modified", "--others", "--exclude-standard", "--", "."}
	for _, p := range patterns {
		args = append(args, ":(exclude,glob)"+p)
	}
	out, err := w.GitRaw(ctx, dir, nil, args...)
	paths := strings.FieldsFunc(out, func(r rune) bool { return r == 0 })
	slices.Sort(paths)
	return slices.Compact(paths), err
}

func (w *Workspace) Ancestor(ctx context.Context, dir, a, b string) (bool, error) {
	// An earlier attempt's commit can disappear from the mirror.
	for _, rev := range []string{a, b} {
		if _, err := w.Git(ctx, dir, nil, "rev-parse", "--verify", rev+"^{commit}"); exitedWith(err, 128) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	_, err := w.Git(ctx, dir, nil, "merge-base", "--is-ancestor", a, b)
	if exitedWith(err, 1) {
		return false, nil
	}
	return err == nil, err
}

// exitedWith reports whether err is git's exit with code.
func exitedWith(err error, code int) bool {
	got, ok := GitExit(err)
	return ok && got == code
}

// Added uses target.MatchPath for architecture globs, as Architecture.Classify does.
func (w *Workspace) Added(ctx context.Context, base, head string, code, tests, comments []string) (int, error) {
	if len(code) == 0 {
		return 0, nil
	}
	diff, paths, err := w.branchPatch(ctx, base, head, func(path string) bool {
		return target.MatchPath(code, path) && !target.MatchPath(tests, path)
	})
	if err != nil {
		return 0, err
	}
	return countChangedLines(diff, paths, comments), nil
}

// Changed counts textual additions and deletions since the merge base.
func (w *Workspace) Changed(ctx context.Context, base, head string) (int, error) {
	_, _, lines, err := w.ChangeCounts(ctx, base, head)
	return lines, err
}

// ChangeCounts measures files and textual additions and deletions since the merge base.
func (w *Workspace) ChangeCounts(ctx context.Context, base, head string) (common string, files, lines int, err error) {
	common, err = w.Git(ctx, w.Mirror(), nil, "merge-base", base, head)
	if err != nil {
		return "", 0, 0, err
	}
	stat, err := gitdiff.Numstat(w.LiteralMirrorGit(ctx), common, head)
	if err != nil {
		return "", 0, 0, err
	}
	files, lines, err = numstatCounts(stat)
	if err != nil {
		return "", 0, 0, err
	}
	return common, files, lines, nil
}

// With -z, a rename has an empty name in the header and two following
// NUL-delimited paths. Binary entries have "-" in both line fields.
func numstatCounts(stat string) (files, lines int, err error) {
	for stat != "" {
		entry, rest, ok := strings.Cut(stat, "\x00")
		fields := strings.SplitN(entry, "\t", 3)
		if !ok || len(fields) != 3 {
			return 0, 0, errors.New("malformed git numstat entry")
		}
		if fields[2] == "" {
			for range 2 {
				var path string
				path, rest, ok = strings.Cut(rest, "\x00")
				if !ok || path == "" {
					return 0, 0, errors.New("missing rename path in git numstat")
				}
			}
		}
		files++
		if fields[0] != "-" || fields[1] != "-" {
			added, addErr := strconv.Atoi(fields[0])
			deleted, delErr := strconv.Atoi(fields[1])
			if addErr != nil || delErr != nil || added < 0 || deleted < 0 || added > math.MaxInt-lines || deleted > math.MaxInt-lines-added {
				return 0, 0, errors.New("invalid line count in git numstat")
			}
			lines += added + deleted
		}
		stat = rest
	}
	return files, lines, nil
}

// branchPatch restricts the merge-base diff to paths selected by include.
func (w *Workspace) branchPatch(ctx context.Context, base, head string, include func(string) bool) (string, []string, error) {
	common, err := w.Git(ctx, w.Mirror(), nil, "merge-base", base, head)
	if err != nil {
		return "", nil, err
	}
	paths, err := w.Changes(ctx, common, head, nil)
	if err != nil {
		return "", nil, err
	}
	paths = slices.DeleteFunc(paths, func(path string) bool { return !include(path) })
	if len(paths) == 0 {
		return "", nil, nil
	}
	diff, err := gitdiff.Patch(w.LiteralMirrorGit(ctx), common, head, paths...)
	return diff, paths, err
}

func (w *Workspace) ChangeAdded(ctx context.Context, dir, base string) (map[string]map[int]bool, error) {
	common, err := w.Git(ctx, dir, nil, "merge-base", "HEAD", base)
	if err != nil {
		return nil, err
	}
	diff, err := w.zeroDiff(ctx, dir, common, "HEAD")
	if err != nil {
		return nil, err
	}
	return AddedLines(diff), nil
}

// LineChanges maps unchanged lines between two commits of the same path.
// Treat moves as a deletion and an addition so an old path cannot accidentally
// authorize a citation. Only cited paths are needed for mapping.
type LineChanges map[string][]gitdiff.Hunk

func (w *Workspace) LineChanges(ctx context.Context, from, head string, paths []string) (LineChanges, error) {
	shifts := LineChanges{}
	if from == head || len(paths) == 0 {
		return shifts, nil
	}
	diff, err := w.lineDiff(ctx, from, head, paths)
	if err != nil {
		return nil, err
	}
	for h := range gitdiff.Hunks(diff) {
		if h.Old.Path != "" {
			h.Lines = nil // location mapping only needs the header ranges
			shifts[h.Old.Path] = append(shifts[h.Old.Path], h)
		}
	}
	return shifts, nil
}

// lineDiff uses fixed flags so line validation sees the actual commit changes.
func (w *Workspace) lineDiff(ctx context.Context, from, head string, paths []string) (string, error) {
	return gitdiff.TextPatch(w.LiteralMirrorGit(ctx), from, head, paths...)
}

func (w *Workspace) LiteralMirrorGit(ctx context.Context) func(...string) ([]byte, error) {
	return func(args ...string) ([]byte, error) {
		return w.GitOutput(ctx, w.Mirror(), "", nil, append([]string{"--literal-pathspecs"}, args...)...)
	}
}

func (w *Workspace) BlobLines(ctx context.Context, rev, path string) ([]string, bool, error) {
	if !filepath.IsLocal(path) || path == "." || filepath.Clean(path) != path {
		return nil, false, nil
	}
	entry, err := w.GitRaw(ctx, w.Mirror(), nil, "--literal-pathspecs", "ls-tree", "-z", rev, "--", path)
	if err != nil {
		return nil, false, err
	}
	mode, _, _ := strings.Cut(entry, " ")
	if mode != "100644" && mode != "100755" {
		return nil, false, nil
	}

	content, err := w.GitRaw(ctx, w.Mirror(), nil, "show", rev+":"+path)
	if err != nil {
		return nil, false, err
	}
	lines := strings.SplitAfter(content, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines, true, nil
}

type Mark struct {
	Path string
	Line int
	Text string
}

func (w *Workspace) Marked(ctx context.Context, rev, marker string) ([]Mark, error) {
	out, err := w.GitRaw(ctx, w.Mirror(), nil, "grep", "--null", "-n", "-I", "-F", "-e", marker, rev, "--")
	if exitedWith(err, 1) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var marks []Mark
	for out != "" {
		path, rest, _ := strings.Cut(out, "\x00")
		number, rest, _ := strings.Cut(rest, "\x00")
		line, err := strconv.Atoi(number)
		if err != nil {
			return nil, fmt.Errorf("git grep line number: %w", err)
		}
		var text string
		text, out, _ = strings.Cut(rest, "\n")
		marks = append(marks, Mark{Path: strings.TrimPrefix(path, rev+":"), Line: line, Text: text})
	}
	return marks, nil
}

func GlobPathspecs(patterns []string) []string {
	paths := make([]string, len(patterns))
	for i, pattern := range patterns {
		paths[i] = ":(glob)" + pattern
	}
	return paths
}

// Matching uses target.MatchPath for architecture globs, as Architecture.Classify does.
func (w *Workspace) Matching(ctx context.Context, dir string, patterns []string) (map[string]bool, error) {
	paths := map[string]bool{}
	if len(patterns) == 0 {
		return paths, nil
	}
	out, err := w.GitRaw(ctx, dir, nil, "ls-files", "-z")
	for path := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		if path != "" && target.MatchPath(patterns, path) {
			paths[path] = true
		}
	}
	return paths, err
}
