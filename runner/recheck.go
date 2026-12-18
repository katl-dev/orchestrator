package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// recheckInputs compares each head to its own merge base with the default
// branch, so changes that arrived on the default branch are left out.
func (r *Runner) recheckInputs(ctx context.Context, reviewed, current string) (map[string][]byte, error) {
	// Keep the mirror's HEAD fixed across all four diffs while other attempts
	// may be fetching a newer default branch.
	unlock, err := r.layout.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if err := os.MkdirAll(r.layout.envTemp(), 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(r.layout.envTemp(), ".recheck-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	inputs := make(map[string][]byte, 3)
	for name, head := range map[string]string{"reviewed.patch": reviewed, "current.patch": current} {
		args := []string{"--git-dir", r.layout.mirror(), "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames"}
		patch, err := runGitRawInput(ctx, nil, nil, append(args, "HEAD..."+head)...)
		if err != nil {
			return nil, fmt.Errorf("compute %s: %w", name, err)
		}
		inputs[name] = patch
		// Keep binary edits in the comparison after stripping their blob hashes.
		zero, err := runGitRawInput(ctx, nil, nil, append(args, "-U0", "--binary", "HEAD..."+head)...)
		if err != nil {
			return nil, fmt.Errorf("compute zero-context %s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), normalizeRecheckPatch(zero), 0o600); err != nil {
			return nil, err
		}
	}

	// A no-index diff returns status 1 when it finds differences. Stream the
	// output because runGitRawInput discards it on a nonzero status.
	var compared bytes.Buffer
	err = runGitOutput(ctx, nil, nil, &compared, "-C", dir, "diff", "--no-index", "--no-color", "--no-ext-diff", "-U0", "--",
		"reviewed.patch", "current.patch")
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return nil, err
		}
	}
	// Omit the outer diff's file headers, which name temporary files. The
	// changed lines still include the signs and headers of the inner patches.
	var interdiff []byte
	if start := bytes.Index(compared.Bytes(), []byte("\n@@")); start >= 0 {
		interdiff = normalizeRecheckPatch(compared.Bytes()[start+1:])
	}
	inputs["interdiff.patch"] = interdiff
	return inputs, nil
}

// normalizeRecheckPatch ignores offsets, function context and blob hashes,
// which can change solely because a rebase moved the base.
func normalizeRecheckPatch(patch []byte) []byte {
	var normalized bytes.Buffer
	for line := range bytes.SplitAfterSeq(patch, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("index ")) {
			continue
		}
		if bytes.HasPrefix(line, []byte("@@")) {
			normalized.WriteString("@@\n")
		} else {
			normalized.Write(line)
		}
	}
	return normalized.Bytes()
}
