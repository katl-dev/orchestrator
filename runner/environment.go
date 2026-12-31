package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/internal/pathname"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/target"
)

const (
	// logTailLines is how much of Nix's log a failure reports.
	logTailLines = 40
	// logKeepBytes bounds what the runner holds of a log while Nix runs.
	logKeepBytes   = 256 << 10
	nixCheckBudget = time.Minute
)

// nixCommand runs nix with args, writes its standard error to log and returns
// its standard output. Tests replace it with a fake.
type nixCommand func(ctx context.Context, args []string, log io.Writer) ([]byte, error)

func execNix(ctx context.Context, args []string, log io.Writer) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "nix", args...)
	cmd.Stderr = log
	cmd.WaitDelay = 5 * time.Second
	return cmd.Output()
}

// envError reports that a shell did not realise: Nix failed or timed out, or
// its output holds no usable environment. It is a fact about the commit.
type envError struct{ log string }

func (e *envError) Error() string { return "the dev shell did not realise:\n" + e.log }

// Deliberate duplication: kindling/internal/sandbox/sandbox.go (buildOnlyVars and
// parseEnv) and kindling/internal/proc/nix.go (Closure) read the same print-dev-env
// output and path-info closure. Join them once kindling launches through
// runner/sandbox, so one realiser serves both and the list is spelled once.
//
// buildOnlyVars are the variables print-dev-env exports that describe the build
// of the shell and not the shell.
var buildOnlyVars = []string{
	"HOME",
	"TMPDIR",
	"TEMP",
	"TMP",
	"TEMPDIR",
	"NIX_BUILD_TOP",
	"PWD",
	"OLDPWD",
	"SHLVL",
	"TERM",
	"SHELL",
	"out",
	"outputs",
	"NIX_LOG_FD",
	"builder",
}

var shellPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// checkNix verifies the machine's Nix configuration, which reaches every
// result: the build sandbox is on and a flake's own settings are not accepted.
// It records the verdict and the Nix system, and logs why a runner is not ready.
func (r *Runner) checkNix(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, nixCheckBudget)
	defer cancel()
	system, err := r.readNixConfig(ctx)
	if err != nil {
		slog.Error("the runner's Nix configuration does not meet the hermetic environment's requirements; agent and build slots are not advertised", "error", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nixSystem, r.nixReady = system, err == nil
}

func (r *Runner) readNixConfig(ctx context.Context) (string, error) {
	var stderr logTail
	out, err := r.nix(ctx, []string{"config", "show", "--json"}, &stderr)
	if err != nil {
		return "", fmt.Errorf("nix config show: %w: %s", err, stderr.String())
	}
	var config map[string]struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(out, &config); err != nil {
		return "", fmt.Errorf("parse nix config: %w", err)
	}
	// Nix prints sandbox as true, false or "relaxed"; only true is the setting.
	if string(config["sandbox"].Value) != "true" {
		return "", fmt.Errorf("nix setting sandbox is %s, want true", config["sandbox"].Value)
	}
	if string(config["accept-flake-config"].Value) != "false" {
		return "", fmt.Errorf("nix setting accept-flake-config is %s, want false", config["accept-flake-config"].Value)
	}
	var system string
	if err := json.Unmarshal(config["system"].Value, &system); err != nil || !shellPattern.MatchString(system) {
		return "", fmt.Errorf("nix setting system is %s", config["system"].Value)
	}
	return system, nil
}

// commitTree returns the tree of a commit of the mirror.
func (r *Runner) commitTree(ctx context.Context, commit string) (string, error) {
	if !gitdiff.IsObjectID(commit) {
		return "", fmt.Errorf("start head %q is not a commit hash", commit)
	}
	return runGit(ctx, "--git-dir", r.layout.mirror(), "rev-parse", "--verify", commit+"^{tree}")
}

// worktreeGitArgs resolves the runner-owned metadata before a worker can edit
// its worktree. Subsequent Git commands do not discover a repository there.
func (r *Runner) worktreeGitArgs(ctx context.Context, worktree string) ([]string, error) {
	dir, err := r.linkedGitDir(ctx, worktree)
	if err != nil {
		return nil, err
	}
	return worktreeGitAt(worktree, dir), nil
}

func (r *Runner) linkedGitDir(ctx context.Context, worktree string) (string, error) {
	dir, err := runGit(ctx, "-C", worktree, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(filepath.Join(r.layout.mirror(), "worktrees"), dir)
	if err != nil || !pathname.ValidComponent(rel) {
		return "", errors.New("the worktree has no linked metadata in the runner mirror")
	}
	return dir, nil
}

func worktreeGitAt(worktree, gitDir string) []string {
	return []string{"-C", worktree, "--git-dir", gitDir, "--work-tree", worktree}
}

// Deliberate duplication: WorktreeTree in kindling/internal/control/gitws/workspace.go
// also snapshots a worktree with a temporary index. Share the Git sequence when
// both callers can use the same repository addressing and index lifecycle.
//
// worktreeTree returns the tree the round would commit: the files of the
// worktree that are tracked or not ignored. A temporary index outside the
// worktree leaves the worktree's own index and the files untouched.
func (r *Runner) worktreeTree(ctx context.Context, worktreeGit []string) (string, error) {
	env, release, err := r.layout.temporaryGitIndex()
	if err != nil {
		return "", err
	}
	defer release()
	var tree string
	for _, args := range [][]string{{"read-tree", "HEAD"}, {"add", "-A"}, {"write-tree"}} {
		out, err := runGitEnv(ctx, env, append(slices.Clone(worktreeGit), args...)...)
		if err != nil {
			return "", err
		}
		tree = out
	}
	return tree, nil
}

// isDefaultBranchCommit reports whether the default branch of the mirror
// already holds commit. A failure of the shell at such a commit is not the
// work item's.
func (r *Runner) isDefaultBranchCommit(ctx context.Context, commit string) (bool, error) {
	_, err := runGit(ctx, "--git-dir", r.layout.mirror(), "merge-base", "--is-ancestor", commit, "HEAD")
	var exit *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return false, nil
	}
	return false, fmt.Errorf("git merge-base: %w", err)
}

// realise returns the environment of the shell of tree. A tree the runner has
// already evaluated for this shell, whose profile still roots the result, is
// answered from runner.db and calls no Nix. Otherwise it exports the tree,
// evaluates the shell once and records the answer, so a repeat finds it.
// The caller holds the build slot.
func (r *Runner) realise(ctx context.Context, item, tree, shell string, timeout time.Duration) (sandbox.Env, error) {
	return r.realiseEnvironment(ctx, item, tree, shell, timeout, false)
}

func (r *Runner) realiseEnvironment(ctx context.Context, item, tree, shell string, timeout time.Duration, accountBuild bool) (sandbox.Env, error) {
	if !shellPattern.MatchString(shell) {
		return sandbox.Env{}, fmt.Errorf("invalid shell name %q", shell)
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	system, release, err := r.claimEnvironment(ctx, tree)
	if err != nil {
		return sandbox.Env{}, err
	}
	defer release()
	if item != "" {
		// A repeat of this round keeps one use for the item and tree. Record
		// it before answering from the cache or realising a fresh profile.
		if _, err := r.db.ExecContext(ctx, "INSERT OR IGNORE INTO environment_uses (tree, work_item) VALUES (?, ?)", tree, item); err != nil {
			return sandbox.Env{}, err
		}
	}
	if env, ok, err := r.cachedEnvironment(ctx, tree, shell); err != nil || ok {
		return env, err
	}
	if accountBuild {
		// A world step can already hold a slot. Count this cache miss
		// without waiting for a build slot that another step may hold.
		r.mu.Lock()
		r.held["build"]++
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.held["build"]--
			// A world command's context can end independently of the
			// runner. Schedule other attempts on the runner's lifetime.
			if r.runCtx != nil {
				if err := r.startWaiting(r.runCtx); err != nil {
					select {
					case r.failures <- fmt.Errorf("realise world environment: %w", err):
					default:
					}
				}
			}
		}()
	}
	var log logTail
	env, err := r.evaluate(ctx, tree, system, shell, &log)
	if err != nil {
		if parent.Err() != nil {
			return sandbox.Env{}, parent.Err()
		}
		if !errors.Is(err, errNix) && !errors.Is(err, errBadEnvironment) {
			return sandbox.Env{}, err
		}
		tail := log.String()
		if tail == "" {
			tail = err.Error()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				tail = fmt.Sprintf("the evaluation exceeded commands.timeout of %s", timeout)
			}
		}
		return sandbox.Env{}, &envError{log: strings.ToValidUTF8(tail, "\uFFFD")}
	}
	if err := r.storeEnvironment(ctx, tree, shell, env); err != nil {
		return sandbox.Env{}, err
	}
	return env, nil
}

// claimEnvironment gives one realisation at a time ownership of a tree's
// profile and cache row. A concurrent caller rechecks the cache after it wakes.
func (r *Runner) claimEnvironment(ctx context.Context, tree string) (string, func(), error) {
	for {
		r.mu.Lock()
		system, active := r.nixSystem, r.realising[tree]
		if system == "" {
			r.mu.Unlock()
			return "", nil, errors.New("the runner's Nix system is unknown")
		}
		if active == nil {
			done := make(chan struct{})
			r.realising[tree] = done
			r.mu.Unlock()
			return system, func() {
				r.mu.Lock()
				defer r.mu.Unlock()
				delete(r.realising, tree)
				close(done)
			}, nil
		}
		r.mu.Unlock()
		select {
		case <-active:
		case <-ctx.Done():
			return "", nil, ctx.Err()
		}
	}
}

var (
	// errNix marks a failed Nix call, whose log the failure reports.
	errNix = errors.New("nix failed")
	// errBadEnvironment marks Nix output the sandbox cannot use.
	errBadEnvironment = errors.New("unusable environment")
)

func (r *Runner) evaluate(ctx context.Context, tree, system, shell string, log *logTail) (sandbox.Env, error) {
	if err := os.MkdirAll(r.layout.envTemp(), 0o700); err != nil {
		return sandbox.Env{}, err
	}
	// Nix cannot open the repository's SHA-256 object format, so it is handed
	// the tree's files exported from the mirror.
	src, err := os.MkdirTemp(r.layout.envTemp(), ".src-")
	if err != nil {
		return sandbox.Env{}, err
	}
	defer r.layout.cleanup(src)
	if err := r.exportTree(ctx, tree, src); err != nil {
		return sandbox.Env{}, err
	}
	// Deliberate duplication: kindling/internal/sandbox/sandbox.go (LoadEnv)
	// also requires a regular lock file. Join them once kindling launches
	// through runner/sandbox.
	lock, err := os.Lstat(filepath.Join(src, "flake.lock"))
	if errors.Is(err, os.ErrNotExist) || (err == nil && !lock.Mode().IsRegular()) {
		return sandbox.Env{}, fmt.Errorf("%w: the source tree needs a regular flake.lock", errBadEnvironment)
	}
	if err != nil {
		return sandbox.Env{}, err
	}

	installable := (&url.URL{Scheme: "path", OmitHost: true, Path: src, Fragment: "devShells." + system + "." + shell}).String()
	profile := r.layout.envProfile(tree)
	out, err := r.nix(ctx, []string{
		"print-dev-env",
		"--json",
		"--profile",
		profile,
		"--no-update-lock-file",
		"--option",
		"accept-flake-config",
		"false",
		installable,
	}, log)
	if err != nil {
		return sandbox.Env{}, fmt.Errorf("%w: %w", errNix, err)
	}
	id, err := filepath.EvalSymlinks(profile)
	if err != nil || sandbox.StoreRoot(id) != id {
		return sandbox.Env{}, fmt.Errorf("%w: the profile %s names no store path", errBadEnvironment, profile)
	}
	closure, err := r.closure(ctx, log, id)
	if err != nil {
		return sandbox.Env{}, err
	}
	env, err := parseEnvironment(out, id, closure)
	if err != nil {
		return sandbox.Env{}, fmt.Errorf("%w: %w", errBadEnvironment, err)
	}
	return env, nil
}

// closure returns the sorted Nix store closure of roots.
func (r *Runner) closure(ctx context.Context, log io.Writer, roots ...string) ([]string, error) {
	// Deliberate duplication: kindling/internal/proc/nix.go (Closure) runs the same
	// query. Join them once kindling launches through runner/sandbox.
	args := append([]string{"path-info", "--recursive"}, roots...)
	out, err := r.nix(ctx, args, log)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNix, err)
	}
	closure := strings.Fields(string(out))
	slices.Sort(closure)
	closure = slices.Compact(closure)
	for _, path := range closure {
		if sandbox.StoreRoot(path) != path {
			return nil, fmt.Errorf("%w: %q is not a store path", errBadEnvironment, path)
		}
	}
	for _, root := range roots {
		if !slices.Contains(closure, root) {
			return nil, fmt.Errorf("%w: %s is missing from its closure", errBadEnvironment, root)
		}
	}
	return closure, nil
}

// parseEnvironment takes the exported variables of print-dev-env's output
// minus the build-only ones, and refuses a shell the sandbox could not run.
func parseEnvironment(data []byte, id string, closure []string) (sandbox.Env, error) {
	var doc struct {
		Variables map[string]struct {
			Type  string          `json:"type"`
			Value json.RawMessage `json:"value"`
		} `json:"variables"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return sandbox.Env{}, fmt.Errorf("parse dev env: %w", err)
	}
	vars := map[string]string{}
	for name, v := range doc.Variables {
		if v.Type != "exported" || slices.Contains(buildOnlyVars, name) {
			continue
		}
		var value string
		if err := json.Unmarshal(v.Value, &value); err != nil {
			continue
		}
		vars[name] = value
	}
	env := sandbox.Env{ID: id, Vars: vars, Closure: closure}
	if err := env.Check(); err != nil {
		return sandbox.Env{}, err
	}
	return env, nil
}

// cachedEnvironment answers from runner.db when the shell was evaluated for the
// tree and its profile still roots that result.
func (r *Runner) cachedEnvironment(ctx context.Context, tree, shell string) (sandbox.Env, bool, error) {
	var cachedShell, id string
	var vars, closure []byte
	err := r.db.QueryRowContext(ctx, "SELECT shell, id, vars, closure FROM environments WHERE tree = ?", tree).Scan(&cachedShell, &id, &vars, &closure)
	if errors.Is(err, sql.ErrNoRows) {
		return sandbox.Env{}, false, nil
	}
	if err != nil {
		return sandbox.Env{}, false, err
	}
	if cachedShell != shell {
		return sandbox.Env{}, false, nil
	}
	env, ok := r.storedEnvironment(tree, id, vars, closure)
	return env, ok, nil
}

// newestEnvironment returns the environment stored last whose profile
// still roots its result, for a unit that has no commit of its own. The tree
// is empty when the runner holds none.
func (r *Runner) newestEnvironment(ctx context.Context) (sandbox.Env, string, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT tree, id, vars, closure FROM environments ORDER BY rowid DESC")
	if err != nil {
		return sandbox.Env{}, "", err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var tree, id string
		var vars, closure []byte
		if err := rows.Scan(&tree, &id, &vars, &closure); err != nil {
			return sandbox.Env{}, "", err
		}
		if env, ok := r.storedEnvironment(tree, id, vars, closure); ok {
			return env, tree, nil
		}
	}
	return sandbox.Env{}, "", rows.Err()
}

// storedEnvironment decodes a row of the environments table. It reports false
// when the tree's profile no longer resolves to id or the row does not decode.
func (r *Runner) storedEnvironment(tree, id string, vars, closure []byte) (sandbox.Env, bool) {
	if resolved, err := filepath.EvalSymlinks(r.layout.envProfile(tree)); err != nil || resolved != id {
		return sandbox.Env{}, false
	}
	env := sandbox.Env{ID: id}
	if json.Unmarshal(vars, &env.Vars) != nil || json.Unmarshal(closure, &env.Closure) != nil {
		return sandbox.Env{}, false
	}
	return env, true
}

// storeEnvironment replaces the row for tree, so a repeat leaves one row and
// the row with the highest rowid is the environment stored last.
func (r *Runner) storeEnvironment(ctx context.Context, tree, shell string, env sandbox.Env) error {
	vars, err := json.Marshal(env.Vars)
	if err != nil {
		return err
	}
	closure, err := json.Marshal(env.Closure)
	if err != nil {
		return err
	}
	_, err = r.db.ExecContext(ctx, `INSERT OR REPLACE INTO environments (tree, shell, id, vars, closure) VALUES (?, ?, ?, ?, ?)`,
		tree, shell, env.ID, vars, closure)
	return err
}

// exportTree writes the files of tree into the empty directory dst.
func (r *Runner) exportTree(ctx context.Context, tree, dst string) error {
	// Give git archive empty attributes so export-ignore and checkout filters
	// cannot change the snapshot. The temporary repository only reads the
	// mirror's object directory and is removed when this export finishes.
	gitDir, err := os.MkdirTemp(r.layout.envTemp(), ".archive-")
	if err != nil {
		return err
	}
	defer r.layout.cleanup(gitDir)
	format, err := runGit(ctx, "--git-dir", r.layout.mirror(), "rev-parse", "--show-object-format")
	if err != nil {
		return err
	}
	if _, err = runGit(ctx, "init", "--bare", "--template=", "--object-format="+format, gitDir); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "--git-dir", gitDir, "--work-tree", gitDir,
		"-c", "core.attributesFile="+os.DevNull, "-c", "core.autocrlf=false", "-c", "tar.umask=0000",
		"archive", "--worktree-attributes", "--format=tar", tree)
	cmd.Dir = gitDir
	cmd.Env = append(cmd.Environ(), "GIT_OBJECT_DIRECTORY="+filepath.Join(r.layout.mirror(), "objects"), "GIT_ATTR_NOSYSTEM=1")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	err = extractTar(pipe, dst)
	if err == nil {
		_, err = io.Copy(io.Discard, pipe)
	}
	if err != nil {
		_ = cmd.Process.Kill()
	}
	if waitErr := cmd.Wait(); err == nil && waitErr != nil {
		err = fmt.Errorf("git archive: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return err
}

// extractTar unpacks a git archive through an os.Root, so no entry can name a
// path outside dst.
func extractTar(in io.Reader, dst string) error {
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	tr := tar.NewReader(in)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := filepath.Clean(hdr.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("archive entry %q is not local", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(name, 0o755)
		case tar.TypeReg:
			if err = root.MkdirAll(filepath.Dir(name), 0o755); err == nil {
				err = writeEntry(root, name, hdr, tr)
			}
		case tar.TypeSymlink:
			if err = root.MkdirAll(filepath.Dir(name), 0o755); err == nil {
				err = root.Symlink(hdr.Linkname, name)
			}
		default:
			err = fmt.Errorf("archive entry %q has unsupported type %q", hdr.Name, hdr.Typeflag)
		}
		if err != nil {
			return err
		}
	}
}

func writeEntry(root *os.Root, name string, hdr *tar.Header, in io.Reader) error {
	mode := os.FileMode(0o644)
	if hdr.Mode&0o111 != 0 {
		mode = 0o755
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, in)
	return errors.Join(err, f.Close())
}

// logTail keeps the end of a log, so a long Nix build holds bounded memory.
type logTail struct{ buf []byte }

func (l *logTail) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	if len(l.buf) > 2*logKeepBytes {
		l.buf = slices.Clone(l.buf[len(l.buf)-logKeepBytes:])
	}
	return len(p), nil
}

// String returns the last logTailLines lines.
func (l *logTail) String() string {
	lines := bytes.SplitAfter(bytes.TrimRight(l.buf, "\n"), []byte("\n"))
	if len(lines) > logTailLines {
		lines = lines[len(lines)-logTailLines:]
	}
	return strings.TrimRight(string(bytes.Join(lines, nil)), "\n")
}

// envHold is the default-branch environment hold: the target's own shell did
// not realise on this runner, so work of its system would fail the same way.
// It is runtime state, kept in memory. A restart drops it and the next failure
// at a default-branch commit sets it again.
type envHold struct {
	envSettings
	// tree is the tree of the default-branch commit that failed.
	tree string
	log  string
}

// envSettings are the target configuration's settings that realising the shell
// depends on, the commit they come from, and any rejected configuration at
// which they still apply.
type envSettings struct {
	shell          string
	timeout        time.Duration
	commit         string
	rejectedCommit string
}

// environmentErrorKeep bounds the log a sync reports.
const environmentErrorKeep = 16 << 10

// environmentError returns what the sync reports of the hold: the end of the
// log, as valid UTF-8. It runs with mu held.
func (r *Runner) environmentError() string {
	if r.hold == nil {
		return ""
	}
	log := r.hold.log
	if len(log) > environmentErrorKeep {
		log = log[len(log)-environmentErrorKeep:]
		for len(log) > 0 && !utf8.RuneStart(log[0]) {
			log = log[1:]
		}
	}
	if log == "" {
		// An empty report would read as a healthy shell.
		log = "the default branch's shell did not realise"
	}
	return strings.ToValidUTF8(log, "\uFFFD")
}

// startRecheck begins realising the shell of trusted/main's HEAD when the hold
// is set, and returns. The recheck holds one build slot, as Prepare does, and
// runs once the interval since the last probe has passed. Only a successful
// realisation of the current default branch clears the hold, so a work item's
// commit never does.
func (r *Runner) startRecheck(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hold == nil || r.rechecking || ctx.Err() != nil || !r.nixReady || r.units == nil ||
		time.Now().Before(r.nextRecheck) || !r.fits(map[string]int32{"build": 1}) {
		return
	}
	r.rechecking = true
	r.held["build"]++
	started := r.hold
	settings := r.target
	// The control plane's settings are the target's current ones: a repair may
	// have changed the shell the failed lease named, and the hold keeps that
	// lease from being replaced. Until a sync brings them, the lease's stand.
	want := started.envSettings
	if settings != nil {
		want = *settings
	}
	deadline := time.Now().Add(want.timeout)
	r.running.Go(func() {
		outcome, err := r.recheckDefaultBranch(ctx, started, want, deadline)

		r.mu.Lock()
		defer r.mu.Unlock()
		r.held["build"]--
		r.rechecking = false
		if err != nil {
			slog.Warn("recheck of the default branch's shell failed", "error", err)
			r.recheckFailures++
		} else {
			r.recheckFailures = 0
		}
		r.nextRecheck = time.Now().Add(r.recheckDelay())
		// A Prepare or sync can change what the runner needs to verify while
		// the probe runs. Apply its result only to the same hold and settings.
		if r.hold == started && r.target == settings {
			switch {
			case outcome.realised:
				r.hold, r.target = nil, nil
			case outcome.failure != nil:
				r.hold = outcome.failure
			}
		}
		if ctx.Err() != nil {
			return
		}
		if err := r.startWaiting(ctx); err != nil {
			select {
			case r.failures <- fmt.Errorf("recheck default branch: %w", err):
			default:
			}
		}
	})
}

// recheckMaxBackoff caps the delay between rechecks that failed to probe.
const recheckMaxBackoff = 15 * time.Minute

// recheckDelay is the time to the next probe: recheckEvery after a probe that
// reached its answer, and after failed probes (a fetch that did not complete,
// say) capped exponential backoff with jitter, so an outage of the remote is not
// polled at a fixed rate by every reporting runner. It runs with mu held.
func (r *Runner) recheckDelay() time.Duration {
	delay := r.recheckEvery
	if r.recheckFailures > 0 {
		delay = min(r.recheckEvery<<min(r.recheckFailures, 10), recheckMaxBackoff)
		if half := delay / 2; half > 0 {
			delay = half + rand.N(half)
		}
	}
	return delay
}

// recheckOutcome is what a probe found of the default branch's shell.
type recheckOutcome struct {
	// realised is set when the current default-branch shell realises.
	realised bool
	// failure is the hold that replaces the probed one, when the shell does not
	// realise at the current head.
	failure *envHold
}

// recheckDefaultBranch syncs trusted/main and realises the shell of its HEAD
// with the settings want, once they apply to that head. A changed configuration
// needs a sync that confirms its settings or reports that it was rejected.
// A tree that already failed with the same shell and timeout calls no Nix: the
// evaluation cache answers when another realisation has succeeded since, and
// otherwise the failure stands. The deadline, one commands.timeout from the
// probe's start, bounds the sync and the evaluation together. An error leaves
// the hold for a later probe.
func (r *Runner) recheckDefaultBranch(ctx context.Context, hold *envHold, want envSettings, deadline time.Time) (recheckOutcome, error) {
	setup, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := r.layout.ensureMirror(setup, r.cfg.Remote); err != nil {
		return recheckOutcome{}, err
	}
	head, err := runGit(setup, "-C", r.layout.trustedMain(), "rev-parse", "HEAD")
	if err != nil {
		return recheckOutcome{}, err
	}
	applies, err := r.settingsApply(setup, want, head)
	if err != nil || !applies {
		return recheckOutcome{}, err
	}
	tree, err := r.commitTree(setup, head)
	if err != nil {
		return recheckOutcome{}, err
	}
	if tree == hold.tree && want.shell == hold.shell && want.timeout == hold.timeout {
		_, cached, err := r.cachedEnvironment(setup, tree, want.shell)
		return recheckOutcome{realised: cached}, err
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return recheckOutcome{}, fmt.Errorf("syncing trusted/main used the command timeout of %s", want.timeout)
	}
	_, err = r.realise(ctx, "", tree, want.shell, remaining)
	var envErr *envError
	switch {
	case err == nil:
		return recheckOutcome{realised: true}, nil
	case errors.As(err, &envErr):
		return recheckOutcome{failure: &envHold{envSettings: want, tree: tree, log: envErr.log}}, nil
	}
	return recheckOutcome{}, err
}

// settingsApply reports whether head has the active configuration or its
// configuration was rejected, leaving the active settings in force.
func (r *Runner) settingsApply(ctx context.Context, want envSettings, head string) (bool, error) {
	if want.commit == "" {
		return false, nil
	}
	if want.commit == head || want.rejectedCommit == head {
		return true, nil
	}
	_, err := runGit(ctx, "--git-dir", r.layout.mirror(), "diff", "--quiet", "--exit-code", want.commit, head, "--", target.ConfigPath)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return false, nil
	case ctx.Err() != nil:
		return false, ctx.Err()
	}
	// An unknown commit exits 128 and is not an answer about the head.
	return false, nil
}
