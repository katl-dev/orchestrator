package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"github.com/katl-dev/orchestrator/target"
	"google.golang.org/protobuf/proto"
)

const rebaseConflictBytes = 256 << 10

type rebaseStep struct {
	tip    string
	result *apiv1.RebaseResult
	env    sandbox.Env
}

func (r *Runner) prepareRebase(ctx context.Context, lease *apiv1.Lease, rebased string) prepareOutcome {
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	if rebased != "" {
		return r.checkRebase(ctx, lease, rebased, timeout)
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
	tip, result, err := r.replayRebase(replay, head, onto)
	return prepareOutcome{step: rebaseStep{tip: tip, result: result}, err: err}
}

func (r *Runner) replayRebase(ctx context.Context, head, onto string) (string, *apiv1.RebaseResult, error) {
	git := []string{"--git-dir", r.layout.mirror()}
	if _, err := runGit(ctx, append(git, "merge-base", onto, head)...); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", nil, errors.New("cannot rebase unrelated histories")
		}
		return "", nil, err
	}
	list, err := runGit(ctx, append(git, "rev-list", "--reverse", "--topo-order", "--parents", onto+".."+head)...)
	if err != nil {
		return "", nil, err
	}
	type replayEntry struct{ commit, parent string }
	var commits []replayEntry
	for line := range strings.SplitSeq(list, "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return "", nil, fmt.Errorf("cannot replay commit %s without exactly one parent", fields[0])
		}
		commits = append(commits, replayEntry{commit: fields[0], parent: fields[1]})
	}
	tip := onto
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
				return "", nil, err
			}
			result, err := rebaseConflicts(ctx, git, tip, commit, merged.String())
			return "", result, err
		}
		tree, _, _ := strings.Cut(merged.String(), "\x00")
		if !gitdiff.IsObjectID(tree) {
			return "", nil, errors.New("git merge-tree did not report a tree")
		}
		tip, err = replayCommit(ctx, git, commit, tree, tip)
		if err != nil {
			return "", nil, err
		}
	}
	return tip, nil, nil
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
func rebaseConflicts(ctx context.Context, git []string, tip, commit, output string) (*apiv1.RebaseResult, error) {
	fields := strings.Split(strings.TrimSuffix(output, "\x00"), "\x00")
	if len(fields) < 3 || !gitdiff.IsObjectID(fields[0]) {
		return nil, errors.New("git merge-tree did not report a conflicted tree")
	}
	tree := fields[0]
	result := &apiv1.RebaseResult{Status: "conflict", Commit: commit}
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
			"--no-ext-diff", "--no-textconv", "--no-renames", tip, tree, "--", path)...); err != nil {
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
