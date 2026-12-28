package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/target"
	"google.golang.org/protobuf/proto"
)

const (
	rebaseConflictBytes = 256 << 10
	resolverRole        = "resolver"
)

type rebaseStep struct {
	tip           string
	firstConflict *apiv1.RebaseResult
	conflict      *replayConflict
	prepared      *prepared
	result        *apiv1.RebaseResult
	env           sandbox.Env
}

type replayConflict struct {
	tip, original, tree string
	paths               []string
	messages            map[string][]string
}

func (r *Runner) prepareRebase(ctx context.Context, lease *apiv1.Lease, input prepareInput) prepareOutcome {
	a := input.rebaseAttempt
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	switch {
	case input.rebased != "":
		outcome := r.checkRebase(ctx, lease, input.rebased, timeout)
		if step, ok := outcome.step.(rebaseStep); ok && step.result.GetStatus() == "environment" && a.firstConflict != nil {
			return prepareOutcome{step: rebaseStep{result: a.firstConflict}}
		}
		return outcome
	case a.rebaseConflict != nil:
		return r.prepareResolver(ctx, lease, a, timeout)
	}
	if err := validateCommandIdentity(lease.GetAttemptId(), lease.GetWorkItem()); err != nil {
		return prepareOutcome{err: err}
	}
	head, onto := lease.GetStartHead(), lease.GetRebaseOnto()
	if !gitdiff.IsObjectID(head) || !gitdiff.IsObjectID(onto) {
		return prepareOutcome{err: fmt.Errorf("rebase requires commit hashes for start head %q and onto %q", head, onto)}
	}
	if timeout <= 0 || len(lease.GetCheck().GetArgs()) == 0 {
		return prepareOutcome{err: errors.New("rebase lease requires a command timeout and a check command")}
	}
	replay, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := r.layout.ensureMirror(replay, r.cfg.Remote); err != nil {
		return prepareOutcome{err: err}
	}
	step, err := r.replayRebase(replay, lease, a)
	return prepareOutcome{step: step, err: err}
}

func (r *Runner) replayRebase(ctx context.Context, lease *apiv1.Lease, a *attempt) (rebaseStep, error) {
	head, onto := lease.GetStartHead(), lease.GetRebaseOnto()
	git := []string{"--git-dir", r.layout.mirror()}
	if _, err := runGit(ctx, append(git, "merge-base", onto, head)...); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return rebaseStep{}, errors.New("cannot rebase unrelated histories")
		}
		return rebaseStep{}, err
	}
	list, err := runGit(ctx, append(git, "rev-list", "--reverse", "--topo-order", "--parents", onto+".."+head)...)
	if err != nil {
		return rebaseStep{}, err
	}
	type replayEntry struct{ commit, parent string }
	var commits []replayEntry
	for line := range strings.SplitSeq(list, "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return rebaseStep{}, fmt.Errorf("cannot replay commit %s without exactly one parent", fields[0])
		}
		commits = append(commits, replayEntry{commit: fields[0], parent: fields[1]})
	}
	tip := onto
	var firstConflict *apiv1.RebaseResult
	for _, entry := range commits {
		commit, parent := entry.commit, entry.parent
		if parent == tip {
			tip = commit
			continue
		}
		var merged bytes.Buffer
		err := runGitOutput(ctx, nil, nil, &merged, append(git, "merge-tree", "--write-tree", "-z",
			"--name-only", "--messages", "--merge-base="+parent, tip, commit)...)
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				return rebaseStep{}, err
			}
		}
		tree, _, _ := strings.Cut(merged.String(), "\x00")
		if !gitdiff.IsObjectID(tree) {
			return rebaseStep{}, errors.New("git merge-tree did not report a tree")
		}
		if err != nil {
			conflict, err := parseRebaseConflict(tip, commit, merged.String())
			if err != nil {
				return rebaseStep{}, err
			}
			result, err := rebaseConflicts(ctx, git, conflict)
			if err != nil {
				return rebaseStep{}, err
			}
			resolution := a.rebaseTurns[rebaseTurnKey{role: resolverRole, original: commit}]
			if resolution != nil && resolution.status == rebaseResolved && resolution.tree == "" {
				resolution, err = r.captureResolution(ctx, a, resolution)
				if err != nil {
					return rebaseStep{}, err
				}
			}
			switch {
			case resolution != nil && resolution.status == rebaseResolved:
				tree = resolution.tree
				if firstConflict == nil {
					firstConflict = result
				}
			case resolution != nil && resolution.status == rebaseHandedOver,
				rebaseRoleLease(lease, resolverRole) == nil || r.cfg.Slots["agent"] == 0:
				r.layout.cleanup(r.layout.rebaseWorktree(lease))
				return rebaseStep{result: result}, nil
			default:
				return rebaseStep{conflict: conflict, result: result}, nil
			}
		}
		tip, err = replayCommit(ctx, git, commit, tree, tip)
		if err != nil {
			return rebaseStep{}, err
		}
	}
	return rebaseStep{tip: tip, firstConflict: firstConflict}, nil
}

// replayCommit writes an object only. Until the passing push is recorded, a
// restart can replay the original lease without changing any ref.
func replayCommit(ctx context.Context, git []string, original, tree, parent string) (string, error) {
	raw, err := runGitRawInput(ctx, nil, nil, append(git, "cat-file", "commit", original)...)
	if err != nil {
		return "", err
	}
	header, message, _ := bytes.Cut(raw, []byte("\n\n"))
	var name, email, date string
	encoding := "UTF-8"
	for line := range strings.SplitSeq(string(header), "\n") {
		if author, ok := strings.CutPrefix(line, "author "); ok {
			left, right, _ := strings.Cut(author, " <")
			name = left
			email, date, _ = strings.Cut(right, "> ")
		}
		if value, ok := strings.CutPrefix(line, "encoding "); ok {
			encoding = value
		}
	}
	if date == "" {
		return "", fmt.Errorf("commit %s has no author date", original)
	}
	env := append(os.Environ(), "GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email, "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME="+runnerCommitName, "GIT_COMMITTER_EMAIL="+runnerCommitEmail)
	return runGitInput(ctx, env, bytes.NewReader(message), append(git, "-c", "commit.gpgsign=false",
		"-c", "i18n.commitEncoding="+encoding, "commit-tree", tree, "-p", parent, "-F", "-")...)
}

// merge-tree -z emits the tree, conflicted paths, an empty field, and
// messages framed as path count, paths, message type and message text.
func parseRebaseConflict(tip, commit, output string) (*replayConflict, error) {
	fields := strings.Split(strings.TrimSuffix(output, "\x00"), "\x00")
	if len(fields) < 3 || !gitdiff.IsObjectID(fields[0]) {
		return nil, errors.New("git merge-tree did not report a conflicted tree")
	}
	tree := fields[0]
	end := 1
	for end < len(fields) && fields[end] != "" {
		end++
	}
	if end == len(fields) {
		return nil, errors.New("git merge-tree did not delimit the conflicted paths")
	}
	paths := slices.Clone(fields[1:end])
	messages := make(map[string][]string, len(paths))
	for _, path := range paths {
		messages[path] = nil
	}
	for fields := fields[end+1:]; len(fields) != 0; {
		count, err := strconv.Atoi(fields[0])
		if err != nil || count < 1 || count > len(fields)-3 {
			return nil, errors.New("git merge-tree reported a malformed conflict message")
		}
		if kind := fields[count+1]; strings.HasPrefix(kind, "CONFLICT") {
			for _, path := range fields[1 : count+1] {
				// A directory rename can conflict without any staged paths.
				if _, known := messages[path]; !known {
					paths = append(paths, path)
				}
				messages[path] = append(messages[path], fields[count+2])
			}
		}
		fields = fields[count+3:]
	}
	if len(paths) == 0 {
		return nil, errors.New("git merge-tree did not report conflicted paths")
	}
	return &replayConflict{tip: tip, original: commit, tree: tree, paths: paths, messages: messages}, nil
}

func rebaseConflicts(ctx context.Context, git []string, parsed *replayConflict) (*apiv1.RebaseResult, error) {
	result := &apiv1.RebaseResult{Status: "conflict", Commit: parsed.original}
	paths, messages := parsed.paths, parsed.messages
	// Budget the paths, omitted count and truncation flags before adding text.
	result.Omitted = int64(len(paths))
	left := rebaseConflictBytes - proto.Size(result)
	var retained []string
	for _, path := range paths {
		conflict := &apiv1.RebaseConflict{Path: strings.ToValidUTF8(path, "�"), Truncated: true}
		size := proto.Size(&apiv1.RebaseResult{Conflicts: []*apiv1.RebaseConflict{conflict}})
		if size > left {
			continue
		}
		left -= size
		result.Omitted--
		conflict.Truncated = false
		result.Conflicts = append(result.Conflicts, conflict)
		retained = append(retained, path)
	}
	// Reserve room for the text field and the enclosing message's length.
	addText := func(conflict *apiv1.RebaseConflict, text string, limit int) bool {
		const framing = 10
		limit = min(limit, left)
		if limit <= framing || text == "" {
			return text != ""
		}
		text = strings.ToValidUTF8(text, "�")
		end := min(len(text), limit-framing)
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
		if end > 0 {
			conflict.Text += text[:end]
			left -= end + framing
		}
		return end < len(text)
	}
	for i, path := range retained {
		for _, message := range messages[path] {
			if addText(result.Conflicts[i], message, left) {
				result.Conflicts[i].Truncated = true
			}
		}
	}
	for i, path := range retained {
		share := left / (len(retained) - i)
		diff := conflictDiff{left: share}
		if err := runGitOutput(ctx, nil, nil, &diff, append(git, "--literal-pathspecs", "diff-tree", "-r", "-p",
			"--no-ext-diff", "--no-textconv", "--no-renames", parsed.tip, parsed.tree, "--", path)...); err != nil {
			return nil, err
		}
		if addText(result.Conflicts[i], diff.buf.String(), share) || diff.cut {
			result.Conflicts[i].Truncated = true
		}
	}
	return result, nil
}

// conflictDiff keeps the beginning of a patch, where its conflict markers
// appear, while allowing Git to finish writing the patch.
type conflictDiff struct {
	buf  bytes.Buffer
	left int
	cut  bool
}

func (d *conflictDiff) Write(p []byte) (int, error) {
	n := min(len(p), d.left)
	d.buf.Write(p[:n])
	d.left -= n
	d.cut = d.cut || n < len(p)
	return len(p), nil
}

func (r *Runner) checkRebase(ctx context.Context, lease *apiv1.Lease, commit string, timeout time.Duration) prepareOutcome {
	treeOf := func(commit string) (string, error) {
		call, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return r.commitTree(call, commit)
	}
	tree, err := treeOf(commit)
	if err != nil {
		return prepareOutcome{err: err}
	}
	env, outcome := r.prepareEnvironment(ctx, lease, commit, tree, timeout, false)
	if outcome.err != nil {
		var evaluation *envError
		if ctx.Err() != nil || !errors.As(outcome.err, &evaluation) {
			return outcome
		}
		onto := lease.GetRebaseOnto()
		baseTree, err := treeOf(onto)
		if err != nil {
			return prepareOutcome{err: err}
		}
		_, base := r.prepareEnvironment(ctx, lease, onto, baseTree, timeout, false)
		if base.defaultBranch || ctx.Err() != nil {
			return base
		}
		return rebaseEnvironmentError(evaluation.log)
	}
	report, operation, logs, err := r.checkCandidate(ctx, lease, "rebase-check", env, commit)
	var stop *commandStopError
	if ctx.Err() != nil || errors.As(err, &stop) {
		return prepareOutcome{err: err}
	}
	if err != nil {
		detail := commandLogTail(logs[len(logs)-1]) + "\n" + err.Error()
		var dependencies *checkDependenciesError
		if errors.As(err, &dependencies) {
			return rebaseEnvironmentError(detail)
		}
		return prepareOutcome{step: rebaseStep{result: &apiv1.RebaseResult{Status: "checks", Report: target.RenderError(operation, detail)}}}
	}
	if !report.Passed {
		return prepareOutcome{step: rebaseStep{result: &apiv1.RebaseResult{Status: "checks", Report: report.Render("")}}}
	}
	return prepareOutcome{step: rebaseStep{result: &apiv1.RebaseResult{Status: "pushed", Commit: commit}, env: env}}
}

func rebaseEnvironmentError(log string) prepareOutcome {
	log = strings.TrimSpace(strings.ToValidUTF8(log, "�"))
	// Leave room for the result's RPC framing even if the original log
	// contains very long lines or expands during UTF-8 replacement.
	if len(log) > logKeepBytes {
		start := len(log) - logKeepBytes
		for !utf8.RuneStart(log[start]) {
			start++
		}
		log = log[start:]
	}
	if log == "" {
		log = "the rebased tree's environment did not prepare"
	}
	return prepareOutcome{step: rebaseStep{result: &apiv1.RebaseResult{Status: "environment", Log: log}}}
}

func (d *diskLayout) rebaseWorktree(lease *apiv1.Lease) string {
	return filepath.Join(d.workDir(lease.GetWorkItem()), "rebase-"+lease.GetAttemptId())
}

func (r *Runner) prepareResolver(ctx context.Context, lease *apiv1.Lease, a *attempt, timeout time.Duration) prepareOutcome {
	conflict := a.rebaseConflict
	handover := prepareOutcome{step: rebaseStep{result: a.rebaseHandover}}
	p, err := r.prepareRole(rebaseRoleLease(lease, resolverRole))
	if err != nil {
		return handover
	}
	if err := validateEnvironmentPaths(lease); err != nil {
		return prepareOutcome{err: err}
	}
	if err := r.clearTurnScratch(lease); err != nil {
		return prepareOutcome{err: err}
	}

	git := []string{"--git-dir", r.layout.mirror()}
	key := rebaseTurnKey{role: resolverRole, original: conflict.original}
	turn := a.rebaseTurns[key]
	p.worktree = r.layout.rebaseWorktree(lease)
	keep := false
	defer func() {
		if !keep && ctx.Err() == nil {
			r.layout.cleanup(p.worktree)
		}
	}()
	setup, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tip := conflict.tip
	if turn == nil {
		commit, err := replayCommit(setup, git, conflict.original, conflict.tree, tip)
		if err != nil {
			return prepareOutcome{err: err}
		}
		// An interrupted prepare has no turn row. Replace only this lease's
		// checkout, including any leftover files from a previous conflict.
		if err := r.layout.remove(p.worktree); err != nil {
			return prepareOutcome{err: err}
		}
		r.layout.mu.Lock()
		_, err = r.layout.linkWorktree(setup, p.worktree, commit)
		r.layout.mu.Unlock()
		if err != nil {
			return prepareOutcome{err: err}
		}
		gitDir, err := r.linkedGitDir(setup, p.worktree)
		if err != nil {
			return prepareOutcome{err: err}
		}
		turn = &rebaseTurn{rebaseTurnKey: key, conflicted: commit, gitDir: gitDir, status: rebaseRunning}
	} else {
		// Repair must see the original markers and any edits from the first turn.
		tip, err = runGit(setup, append(git, "rev-parse", turn.conflicted+"^")...)
		if err != nil {
			return handover
		}
		if _, err := os.Stat(p.worktree); err != nil {
			return handover
		}
	}

	onto := lease.GetRebaseOnto()
	tree, err := r.commitTree(setup, onto)
	if err != nil {
		return prepareOutcome{err: err}
	}
	p.brief, err = resolverBrief(setup, git, onto, tip, conflict)
	if err != nil {
		return prepareOutcome{err: err}
	}
	env, outcome := r.prepareEnvironment(ctx, lease, onto, tree, timeout, false)
	if outcome.err != nil {
		return outcome
	}
	p.env = env
	if turn.repair != "" {
		var session *agent.Session
		if turn.session != "" {
			value := agent.Session(turn.session)
			session = &value
		}
		// A rebase lease records no terminal cause.
		_, err = r.prepareReadRepair(p, turn.repair, session)
	} else {
		_, err = r.prepareLaunch(p, p.brief, nil)
	}
	if err != nil {
		return handover
	}
	if err := r.prepareHarnessClosure(ctx, p, timeout); err != nil {
		return prepareOutcome{err: err}
	}
	p.rebaseTurn = turn
	keep = true
	return prepareOutcome{step: rebaseStep{prepared: p}}
}

func resolverBrief(ctx context.Context, git []string, onto, tip string, conflict *replayConflict) (string, error) {
	message, err := runGit(ctx, append(git, "show", "-s", "--format=%B", conflict.original)...)
	if err != nil {
		return "", err
	}
	var brief strings.Builder
	fmt.Fprintf(&brief, "Rebase onto %s. Resolve original commit %s.\n\nCommit message:\n%s\n\n", onto, conflict.original, message)
	fmt.Fprintf(&brief, "Marker side %s is the base including commits already replayed. Side %s is the original commit being replayed.\n", tip, conflict.original)
	for _, path := range conflict.paths {
		fmt.Fprintf(&brief, "\n### %q\n", path)
		for _, message := range conflict.messages[path] {
			fmt.Fprintln(&brief, message)
		}
	}
	return strings.ToValidUTF8(brief.String(), "�"), nil
}

func (r *Runner) captureResolution(ctx context.Context, a *attempt, turn *rebaseTurn) (*rebaseTurn, error) {
	dir := r.layout.rebaseWorktree(a.lease)
	tree, err := r.resolutionTree(ctx, a, turn, dir)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	resolution := *turn
	if err != nil {
		slog.Warn("could not capture rebase resolution", "attempt", a.lease.GetAttemptId(), "error", err)
		resolution.status = rebaseHandedOver
	} else {
		resolution.tree = tree
	}
	if err := writeRebaseTurn(r.db, a.lease.GetAttemptId(), &resolution); err != nil {
		return nil, err
	}
	a.rebaseTurns[turn.rebaseTurnKey] = &resolution
	r.layout.cleanup(dir)
	return &resolution, nil
}

func (r *Runner) resolutionTree(ctx context.Context, a *attempt, turn *rebaseTurn, dir string) (string, error) {
	// Use the linked metadata acquired before the model could edit the
	// checkout, as delivery does when it snapshots a candidate.
	worktreeGit := worktreeGitAt(dir, turn.gitDir)
	tree, err := r.worktreeTree(ctx, worktreeGit)
	if err != nil {
		return "", err
	}
	git := []string{"--git-dir", r.layout.mirror()}
	tip, err := runGit(ctx, append(git, "rev-parse", turn.conflicted+"^")...)
	if err != nil {
		return "", err
	}
	// Only labels from this merge identify its markers. The project can
	// legitimately contain conflict-marker examples with other labels.
	_, err = runGit(ctx, append(git, "grep", "-a", "-q", "-F", "-e", "<<<<<<< "+tip, "-e", ">>>>>>> "+turn.original, tree, "--")...)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return "", errors.New("conflict markers remain in the resolver worktree")
	case !errors.As(err, &exit) || exit.ExitCode() != 1:
		return "", err
	}
	commit, err := replayCommit(ctx, git, turn.original, tree, tip)
	if err != nil {
		return "", err
	}
	listing, err := r.scanCandidate(ctx, a, turn.conflicted, commit)
	if err != nil {
		return "", err
	}
	if listing != "" {
		return "", errors.New("model sign-in in rebase resolution")
	}
	return tree, nil
}
