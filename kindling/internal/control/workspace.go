package control

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

// workspace owns kindling's clone of the target repository: one bare mirror
// and one worktree per issue. Agents never run git; kindling commits and
// pushes for them.
type workspace struct {
	root  string // state directory
	repo  string // owner/name
	token func(context.Context) (string, error)
	ident github.Account

	mirrorOnce sync.Once
	mirrorBusy chan struct{}
}

func (w *workspace) mirror() string { return filepath.Join(w.root, "mirror.git") }

// Deliberate duplication: runner/layout.go's diskLayout.lock also supports
// cancellable mirror waits. Share a lock when both workspaces can use the same
// locking representation and lifecycle.
func (w *workspace) lockMirror(ctx context.Context) (unlock func(), err error) {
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

func (w *workspace) issueDir(n int) string {
	if n == windowJob {
		return filepath.Join(w.root, "work", "spread-window")
	}
	return filepath.Join(w.root, "work", fmt.Sprintf("issue-%d", n))
}

// head bounds the local lookup during both switch drain and job admission.
func (w *workspace) head(ctx context.Context, work string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return w.git(ctx, work, nil, "rev-parse", "HEAD")
}

func (w *workspace) commitMessage(ctx context.Context, work, head string) (string, error) {
	return w.git(ctx, work, nil, "log", "-1", "--format=%B", head)
}

// git runs git with hooks disabled, because worktrees hold agent-written files.
func (w *workspace) git(ctx context.Context, dir string, stdin []byte, args ...string) (string, error) {
	out, err := w.gitRaw(ctx, dir, stdin, args...)
	return strings.TrimSpace(out), err
}

// gitRaw is git's output as written, without trimming.
func (w *workspace) gitRaw(ctx context.Context, dir string, stdin []byte, args ...string) (string, error) {
	out, err := w.gitOutput(ctx, dir, "", stdin, args...)
	return string(out), err
}

func (w *workspace) gitOutput(ctx context.Context, dir, index string, stdin []byte, args ...string) ([]byte, error) {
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

func (w *workspace) gitCommand(ctx context.Context, dir, index string, stdin []byte, args ...string) (*exec.Cmd, error) {
	base := []string{
		"-c", "credential.helper=",
		"-c", "core.hooksPath=/dev/null",
	}
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, gitTokenEnv+"=")
	})
	env = append(env,
		"GIT_AUTHOR_NAME="+w.ident.Name(), "GIT_AUTHOR_EMAIL="+w.ident.Email(),
		"GIT_COMMITTER_NAME="+w.ident.Name(), "GIT_COMMITTER_EMAIL="+w.ident.Email(),
	)
	command := proc.Command
	switch args[0] {
	case "update-ref":
		// Git removes ref lock files on SIGTERM. Kept-ref updates run without helpers.
		command = proc.TermCommand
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
	cmd := command(ctx, "git", append(base, args...)...)
	cmd.Env = env
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	cmd.Stdin = bytes.NewReader(stdin)
	return cmd, nil
}

// sync creates the mirror if needed and fetches every branch into
// refs/remotes/origin. It returns the context's error if the context ends
// while another fetch holds the mirror.
func (w *workspace) sync(ctx context.Context) error {
	unlock, err := w.lockMirror(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Stat(w.mirror()); os.IsNotExist(err) {
		url := gitHubOrigin + "/" + w.repo + ".git"
		if _, err := w.git(ctx, "", nil, "clone", "--bare", url, w.mirror()); err != nil {
			return err
		}
		if _, err := w.git(ctx, w.mirror(), nil, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
			return err
		}
	}
	_, err = w.git(ctx, w.mirror(), nil, "fetch", "--prune", "origin")
	return err
}

// checkout replaces the issue's worktree with a clean, detached one at rev.
// Delivery restores kept work separately, after establishing this base.
func (w *workspace) checkout(ctx context.Context, n int, rev string) (string, error) {
	return w.checkoutAt(ctx, w.issueWorktree(n), rev)
}

func (w *workspace) issueWorktree(n int) string { return filepath.Join(w.issueDir(n), "src") }

// checkoutBase is checkout into a worktree of its own, so that evaluating the
// base's environment leaves the issue's worktree alone.
func (w *workspace) checkoutBase(ctx context.Context, n int, rev string) (string, error) {
	return w.checkoutAt(ctx, filepath.Join(w.issueDir(n), "base"), rev)
}

func (w *workspace) checkoutAt(ctx context.Context, dir, rev string) (string, error) {
	unlock, err := w.lockMirror(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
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
	if err := w.stage(ctx, dir, ""); err != nil {
		return "", err
	}
	if _, err := w.git(ctx, dir, nil, "diff", "--cached", "--quiet"); err == nil {
		return "", nil
	}
	return w.commitStaged(ctx, dir, message)
}

// commitEmpty gives a draft-only answer a new head after commit has confirmed
// the worktree is unchanged. Delivery detects repeats by the exact pushed head.
func (w *workspace) commitEmpty(ctx context.Context, dir, message string) (string, error) {
	return w.commitStaged(ctx, dir, message, "--allow-empty")
}

func (w *workspace) commitStaged(ctx context.Context, dir, message string, flags ...string) (string, error) {
	if _, err := w.git(ctx, dir, []byte(message), append([]string{"commit", "-q", "-F", "-"}, flags...)...); err != nil {
		return "", err
	}
	return w.head(ctx, dir)
}

// push moves branch to head only if it is still at expected ("" meaning it
// must not exist). A repeat after a lost response can be detected by comparing
// the remote head with head.
func (w *workspace) push(ctx context.Context, dir, branch, expected, head string) error {
	ref := "refs/heads/" + branch
	_, err := w.git(ctx, dir, nil, "push", "origin", head+":"+ref, "--force-with-lease="+ref+":"+expected)
	return err
}

// rebase replays dir's commits onto onto. It reports false, with dir back at
// its starting commit, when a commit does not apply cleanly.
func (w *workspace) rebase(ctx context.Context, dir, onto string) (bool, error) {
	if _, err := w.git(ctx, dir, nil, "rebase", onto); err != nil {
		if _, aerr := w.git(ctx, dir, nil, "rebase", "--abort"); aerr != nil {
			return false, fmt.Errorf("%w; abort: %w", err, aerr)
		}
		return false, nil
	}
	return true, nil
}

// replay applies the whole change of commit, from its merge base with dir's
// HEAD, onto dir's worktree without committing, and returns the files left
// with conflict markers. One combined change gives the resolver one set of
// conflicts, where a rebase would stop once per commit.
func (w *workspace) replay(ctx context.Context, dir, commit string) ([]string, error) {
	_, mergeErr := w.git(ctx, dir, nil, "merge", "--squash", commit)
	out, err := w.git(ctx, dir, nil, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	conflicted := strings.Fields(out)
	if mergeErr != nil && len(conflicted) == 0 {
		return nil, mergeErr
	}
	return conflicted, nil
}

// conflictMarkers returns "file:line" for each line in files, relative to dir,
// that is still a conflict marker.
func conflictMarkers(dir string, files []string) ([]string, error) {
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

// branchChanges lists what head changes from its merge base with base.
func (w *workspace) branchChanges(ctx context.Context, base, head string, paths []string) ([]string, error) {
	common, err := w.git(ctx, w.mirror(), nil, "merge-base", base, head)
	if err != nil {
		return nil, err
	}
	return w.changes(ctx, common, head, paths)
}

// changes lists paths changed between two trees, including deletions and both
// paths of a rename.
func (w *workspace) changes(ctx context.Context, from, to string, paths []string) ([]string, error) {
	return gitdiff.Paths(func(args ...string) ([]byte, error) {
		return w.gitOutput(ctx, w.mirror(), "", nil, args...)
	}, from, to, paths...)
}

// changeID names the change rev makes against its merge base with base: the
// hash of that diff, byte for byte. Two revs with the same ID make the same
// change whatever they are based on, so it is the one definition of "the same
// change" for a rebase that kept the diff. A rev the mirror lacks has none.
func (w *workspace) changeID(ctx context.Context, base, rev string) (string, error) {
	if !w.hasCommit(ctx, rev) {
		return "", fmt.Errorf("change of %s: not in the mirror", rev)
	}
	out, err := w.gitRaw(ctx, w.mirror(), nil, "diff", "--no-color", "--no-ext-diff", "--binary", "--full-index", base+"..."+rev)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(out))
	return hex.EncodeToString(sum[:]), nil
}

// changedFrom lists added and modified paths in the worktree since its merge base.
func (w *workspace) changedFrom(ctx context.Context, dir, base, pathspec string) ([]string, error) {
	common, err := w.git(ctx, dir, nil, "merge-base", "HEAD", base)
	if err != nil {
		return nil, err
	}
	tracked, err := w.gitRaw(ctx, dir, nil, "diff", "--name-only", "-z", "--no-renames", "--diff-filter=AM", common, "--", pathspec)
	if err != nil {
		return nil, err
	}
	untracked, err := w.gitRaw(ctx, dir, nil, "ls-files", "-z", "--others", "--exclude-standard", "--", pathspec)
	if err != nil {
		return nil, err
	}
	paths := strings.FieldsFunc(tracked+untracked, func(r rune) bool { return r == 0 })
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

func (w *workspace) differs(ctx context.Context, from, to string, paths []string) (bool, error) {
	pathsChanged, err := w.branchChanges(ctx, from, to, paths)
	return len(pathsChanged) > 0, err
}

// commitWithTree finds the newest commit on ref's first-parent history with
// the given tree.
func (w *workspace) commitWithTree(ctx context.Context, ref, tree string) (string, error) {
	out, err := w.git(ctx, w.mirror(), nil, "log", "--first-parent", "--no-show-signature", "--format=%H %T", ref, "--")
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

// touches compares a merged commit to its first parent on the receiving branch.
func (w *workspace) touches(ctx context.Context, commit string, paths []string) (bool, error) {
	args := append([]string{"diff", "--quiet", commit + "^", commit, "--"}, paths...)
	_, err := w.git(ctx, w.mirror(), nil, args...)
	if code, ok := gitExit(err); ok && code == 1 {
		return true, nil
	}
	return false, err
}

func (w *workspace) contains(ctx context.Context, dir, descendant, ancestor string) (bool, error) {
	_, err := w.git(ctx, dir, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if code, ok := gitExit(err); ok && code == 1 {
		return false, nil
	}
	return err == nil, err
}

func gitExit(err error) (int, bool) {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), true
	}
	return 0, false
}

func (w *workspace) hasCommit(ctx context.Context, rev string) bool {
	_, err := w.git(ctx, w.mirror(), nil, "cat-file", "-e", rev+"^{commit}")
	return err == nil
}

// diff returns the change from base to HEAD in dir.
func (w *workspace) diff(ctx context.Context, dir, base string) (string, error) {
	return w.git(ctx, dir, nil, "diff", base+"...HEAD")
}

// changesSince diffs prev and dir's HEAD with zero context, whatever their
// ancestry. After a rebase the diff also includes what the base gained.
// Renames appear as a deletion plus an addition.
// It fails when prev is no longer in the mirror.
//
// Deliberate duplication: reviewJob, scoutJob and archReviewJob in delivery.go
// each launch changes.patch with their own ancestry and error handling. Share
// that launch setup if a fourth job needs the patch or its name or format changes.
func (w *workspace) changesSince(ctx context.Context, dir, prev string) (string, error) {
	return w.zeroDiff(ctx, dir, prev, "HEAD")
}

func (w *workspace) zeroDiff(ctx context.Context, dir, from, to string) (string, error) {
	return gitdiff.Patch(func(args ...string) ([]byte, error) {
		return w.gitOutput(ctx, dir, "", nil, args...)
	}, from, to)
}

func (w *workspace) stage(ctx context.Context, dir, index string) error {
	_, err := w.gitOutput(ctx, dir, index, nil, "add", "-A")
	return err
}

// Deliberate duplication: worktreeTree in runner/environment.go also snapshots
// a worktree with a temporary index. Share the Git sequence when both callers
// can use the same repository addressing and index lifecycle.
//
// worktreeTree identifies the files a commit would include, including new files
// and deletions. Seed a private index from HEAD so even unresolved conflict
// stages in the worktree's real index survive taking the snapshot.
func (w *workspace) worktreeTree(ctx context.Context, dir string) (string, error) {
	temp, err := os.MkdirTemp("", "kindling-index-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(temp) }()
	index := filepath.Join(temp, "index")
	if _, err := w.gitOutput(ctx, dir, index, nil, "read-tree", "HEAD"); err != nil {
		return "", err
	}
	if err := w.stage(ctx, dir, index); err != nil {
		return "", err
	}
	out, err := w.gitOutput(ctx, dir, index, nil, "write-tree")
	return strings.TrimSpace(string(out)), err
}

// materializeTree reconstructs Git's bytes and modes in an empty directory,
// including files that export-ignore or checkout filters would omit or change.
func (w *workspace) materializeTree(ctx context.Context, dir, tree, dest string) error {
	list, err := w.gitOutput(ctx, dir, "", nil, "ls-tree", "-rzt", tree)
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

// keptRefTimeout stays below hardStopGrace so a stalled pre-push write can
// return and the job can unwind before Run abandons it.
const keptRefTimeout = 5 * time.Second

func keptRef(n int) string {
	return fmt.Sprintf("refs/kindling/kept/issue-%d", n)
}

func (w *workspace) keep(ctx context.Context, dir string, n int, parent string) error {
	tree, err := w.worktreeTree(ctx, dir)
	if err != nil {
		return err
	}
	return w.keepTree(ctx, dir, n, tree, parent)
}

func (w *workspace) keepTree(ctx context.Context, dir string, n int, tree, parent string) error {
	// The delivery may already have committed the tree. Restore diffs the
	// snapshot against its parent, so use the delivery's starting commit.
	commit, err := w.git(ctx, dir, nil, "commit-tree", tree, "-p", parent, "-m", fmt.Sprintf("kindling kept state of issue %d", n))
	if err != nil {
		return err
	}
	return w.setKept(ctx, n, commit)
}

func (w *workspace) setKept(ctx context.Context, n int, commit string) error {
	ctx, cancel := context.WithTimeout(ctx, keptRefTimeout)
	defer cancel()
	// Replacing the ref leaves one snapshot per issue, with the same parent
	// and tree on a repeat.
	_, err := w.git(ctx, w.mirror(), nil, "update-ref", keptRef(n), commit)
	return err
}

func (w *workspace) restore(ctx context.Context, dir string, n int) (applied bool, patch string, err error) {
	ref := keptRef(n)
	if _, err := w.git(ctx, dir, nil, "show-ref", "--verify", "--quiet", ref); err != nil {
		if code, ok := gitExit(err); ok && code == 1 {
			return false, "", nil
		}
		return false, "", err
	}
	refs, err := w.git(ctx, dir, nil, "rev-parse", "HEAD", ref+"^")
	if err != nil {
		return false, "", err
	}
	head, parent, _ := strings.Cut(refs, "\n")
	// Preserve the final newline and any whitespace that belongs to the patch.
	rawPatch, err := w.gitOutput(ctx, dir, "", nil, "diff", "--binary", "--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", parent, ref)
	patch = string(rawPatch)
	if err != nil || patch == "" {
		return false, "", err
	}
	dirty, err := w.git(ctx, dir, nil, "status", "--porcelain")
	if err != nil {
		return false, "", err
	}
	if head != parent || dirty != "" {
		return false, patch, nil
	}
	// Apply only to the worktree. The index and HEAD stay at the starting point.
	if _, err := w.git(ctx, dir, []byte(patch), "apply", "--whitespace=nowarn", "-"); err != nil {
		return false, patch, err
	}
	return true, "", nil
}

func (w *workspace) drop(ctx context.Context, n int) error {
	ctx, cancel := context.WithTimeout(ctx, keptRefTimeout)
	defer cancel()
	// Deleting a missing ref is also success.
	_, err := w.git(ctx, w.mirror(), nil, "update-ref", "-d", keptRef(n))
	return err
}

// dropCommit drops the kept work only while it is commit. A missing ref, or
// one that names other work, is left as it is.
func (w *workspace) dropCommit(ctx context.Context, n int, commit string) error {
	ctx, cancel := context.WithTimeout(ctx, keptRefTimeout)
	defer cancel()
	ref := keptRef(n)
	got, err := w.git(ctx, w.mirror(), nil, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil || got == "" || got != commit {
		return err
	}
	_, err = w.git(ctx, w.mirror(), nil, "update-ref", "-d", ref, commit)
	return err
}

// amend folds every uncommitted change in dir into its HEAD commit, keeping
// the message, and returns the resulting HEAD.
func (w *workspace) amend(ctx context.Context, dir string) (string, error) {
	if err := w.stage(ctx, dir, ""); err != nil {
		return "", err
	}
	if _, err := w.git(ctx, dir, nil, "diff", "--cached", "--quiet"); err != nil {
		if _, err := w.git(ctx, dir, nil, "commit", "-q", "--amend", "--no-edit"); err != nil {
			return "", err
		}
	}
	return w.head(ctx, dir)
}

// discard returns dir to its HEAD commit, dropping uncommitted changes and
// untracked files.
func (w *workspace) discard(ctx context.Context, dir string) error {
	if _, err := w.git(ctx, dir, nil, "reset", "-q", "--hard"); err != nil {
		return err
	}
	_, err := w.git(ctx, dir, nil, "clean", "-q", "-fd")
	return err
}

// addedLines reads the new-side lines a -U0 diff adds. Context and deleted
// lines are not added, an omitted count is 1, and a count of 0, a pure
// deletion, adds none.
//
// Deliberate duplication: countChangedLines (called by workspace.added) also reads
// added lines from a patch. addedLines keeps every location for validation.
// Parse locations and text together if a caller needs both results from the
// same patch.
func addedLines(diff string) map[string]map[int]bool {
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

// Deliberate duplication: addedLines (called by workspace.changeAdded) also
// reads added lines from a patch. countChangedLines uses the text to filter lines
// for the scout threshold. Parse locations and text together if a caller needs
// both results from the same patch. With allChanges it instead counts every
// added and deleted line on every path, which is the pull request's size.
func countChangedLines(diff string, paths, comments []string, allChanges bool) int {
	total := 0
	for hunk := range gitdiff.Hunks(diff) {
		// Even literal pathspecs include descendants if a file becomes a
		// directory. Count only the paths selected by the architecture globs.
		if !allChanges && !slices.Contains(paths, hunk.New.Path) {
			continue
		}
		for _, line := range hunk.Lines {
			if allChanges {
				if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
					total++
				}
				continue
			}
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

// interdiff compares the change reviewed made against base with the change head
// makes, each from its merge base with base. It compares the changed lines
// only, without context, blob hashes or line numbers, which differ whenever the
// base moved, so it is empty when a rebase kept the change.
func (w *workspace) interdiff(ctx context.Context, dir, base, reviewed, head string) (string, error) {
	tmp, err := os.MkdirTemp("", "kindling-interdiff-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	for name, rev := range map[string]string{"reviewed.patch": reviewed, "current.patch": head} {
		patch, err := w.git(ctx, dir, nil, "diff", "-U0", base+"..."+rev)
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

// outside lists the paths in dir that differ from HEAD, untracked files
// included, and match none of patterns. Patterns are git globs, applied by git
// itself as exclusions so that they mean the same as self.paths do for
// changes. Empty patterns allow every path.
func (w *workspace) outside(ctx context.Context, dir string, patterns []string) ([]string, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	args := []string{"ls-files", "-z", "--modified", "--others", "--exclude-standard", "--", "."}
	for _, p := range patterns {
		args = append(args, ":(exclude,glob)"+p)
	}
	out, err := w.gitRaw(ctx, dir, nil, args...)
	paths := strings.FieldsFunc(out, func(r rune) bool { return r == 0 })
	slices.Sort(paths)
	return slices.Compact(paths), err
}

func (w *workspace) ancestor(ctx context.Context, dir, a, b string) (bool, error) {
	// An earlier attempt's commit can disappear from the mirror.
	for _, rev := range []string{a, b} {
		if _, err := w.git(ctx, dir, nil, "rev-parse", "--verify", rev+"^{commit}"); exitedWith(err, 128) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	_, err := w.git(ctx, dir, nil, "merge-base", "--is-ancestor", a, b)
	if exitedWith(err, 1) {
		return false, nil
	}
	return err == nil, err
}

// exitedWith reports whether err is git's exit with code.
func exitedWith(err error, code int) bool {
	got, ok := gitExit(err)
	return ok && got == code
}

// added uses target.MatchPath for architecture globs, as Architecture.Classify does.
func (w *workspace) added(ctx context.Context, base, head string, code, tests, comments []string) (int, error) {
	if len(code) == 0 {
		return 0, nil
	}
	diff, paths, err := w.branchPatch(ctx, base, head, func(path string) bool {
		return target.MatchPath(code, path) && !target.MatchPath(tests, path)
	})
	if err != nil {
		return 0, err
	}
	return countChangedLines(diff, paths, comments, false), nil
}

// changed counts textual additions and deletions since the merge base.
func (w *workspace) changed(ctx context.Context, base, head string) (int, error) {
	diff, _, err := w.branchPatch(ctx, base, head, nil)
	if err != nil {
		return 0, err
	}
	return countChangedLines(diff, nil, nil, true), nil
}

// branchPatch restricts the merge-base diff to paths selected by include.
// A nil predicate requests the whole diff with rename detection for PR sizing.
func (w *workspace) branchPatch(ctx context.Context, base, head string, include func(string) bool) (string, []string, error) {
	common, err := w.git(ctx, w.mirror(), nil, "merge-base", base, head)
	if err != nil {
		return "", nil, err
	}
	git := w.literalMirrorGit(ctx)
	if include == nil {
		diff, err := gitdiff.PatchWithRenames(git, common, head)
		return diff, nil, err
	}
	paths, err := w.changes(ctx, common, head, nil)
	if err != nil {
		return "", nil, err
	}
	paths = slices.DeleteFunc(paths, func(path string) bool { return !include(path) })
	if len(paths) == 0 {
		return "", nil, nil
	}
	diff, err := gitdiff.Patch(git, common, head, paths...)
	return diff, paths, err
}

func (w *workspace) changeAdded(ctx context.Context, dir, base string) (map[string]map[int]bool, error) {
	common, err := w.git(ctx, dir, nil, "merge-base", "HEAD", base)
	if err != nil {
		return nil, err
	}
	diff, err := w.zeroDiff(ctx, dir, common, "HEAD")
	if err != nil {
		return nil, err
	}
	return addedLines(diff), nil
}

// lineChanges maps unchanged lines between two commits of the same path.
// Treat moves as a deletion and an addition so an old path cannot accidentally
// authorize a citation. Only cited paths are needed for mapping.
type lineChanges map[string][]gitdiff.Hunk

func (w *workspace) lineChanges(ctx context.Context, from, head string, paths []string) (lineChanges, error) {
	shifts := lineChanges{}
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
func (w *workspace) lineDiff(ctx context.Context, from, head string, paths []string) (string, error) {
	return gitdiff.TextPatch(w.literalMirrorGit(ctx), from, head, paths...)
}

func (w *workspace) literalMirrorGit(ctx context.Context) func(...string) ([]byte, error) {
	return func(args ...string) ([]byte, error) {
		return w.gitOutput(ctx, w.mirror(), "", nil, append([]string{"--literal-pathspecs"}, args...)...)
	}
}

func (shifts lineChanges) currentRange(r Range) (Range, bool) {
	line, count, ok := gitdiff.TranslateRange(r.Line, r.Lines, shifts[r.Path])
	if !ok {
		return Range{}, false
	}
	r.Line, r.Lines = line, count
	return r, r.Lines <= maxScoutRangeLines
}

func (shifts lineChanges) currentLocations(old []Location) []Location {
	var current []Location
	for _, at := range old {
		r, ok := shifts.currentRange(Range{Path: at.Path, Line: at.Line, Lines: 1})
		if ok {
			current = append(current, Location{Path: r.Path, Line: r.Line})
		}
	}
	return current
}

func (w *workspace) blobLines(ctx context.Context, rev, path string) ([]string, bool, error) {
	if !filepath.IsLocal(path) || path == "." || filepath.Clean(path) != path {
		return nil, false, nil
	}
	entry, err := w.gitRaw(ctx, w.mirror(), nil, "--literal-pathspecs", "ls-tree", "-z", rev, "--", path)
	if err != nil {
		return nil, false, err
	}
	mode, _, _ := strings.Cut(entry, " ")
	if mode != "100644" && mode != "100755" {
		return nil, false, nil
	}

	content, err := w.gitRaw(ctx, w.mirror(), nil, "show", rev+":"+path)
	if err != nil {
		return nil, false, err
	}
	lines := strings.SplitAfter(content, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines, true, nil
}

func (w *workspace) excerpt(ctx context.Context, rev string, r Range) (string, error) {
	lines, found, err := w.blobLines(ctx, rev, r.Path)
	if err != nil {
		return "", err
	}
	if !found || !validRange(r, len(lines)) {
		return "", fmt.Errorf("range %s:%d (%d lines) is outside the file", r.Path, r.Line, r.Lines)
	}
	return strings.Join(lines[r.Line-1:r.Line-1+r.Lines], ""), nil
}

type Mark struct {
	Path string
	Line int
	Text string
}

func (w *workspace) marked(ctx context.Context, rev, marker string) ([]Mark, error) {
	out, err := w.gitRaw(ctx, w.mirror(), nil, "grep", "--null", "-n", "-I", "-F", "-e", marker, rev, "--")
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

func globPathspecs(patterns []string) []string {
	paths := make([]string, len(patterns))
	for i, pattern := range patterns {
		paths[i] = ":(glob)" + pattern
	}
	return paths
}

// matching uses target.MatchPath for architecture globs, as Architecture.Classify does.
func (w *workspace) matching(ctx context.Context, dir string, patterns []string) (map[string]bool, error) {
	paths := map[string]bool{}
	if len(patterns) == 0 {
		return paths, nil
	}
	out, err := w.gitRaw(ctx, dir, nil, "ls-files", "-z")
	for path := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		if path != "" && target.MatchPath(patterns, path) {
			paths[path] = true
		}
	}
	return paths, err
}
