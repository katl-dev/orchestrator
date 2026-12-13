package runner

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"golang.org/x/sys/unix"
)

// readTurnEnded runs with mu held, including when an adopted unit exits.
func (r *Runner) readTurnEnded(a *attempt, result *apiv1.AttemptResult) error {
	if result.GetOutcome() != string(measures.OutcomeDone) {
		return r.endAttempt(a, result)
	}
	id := a.lease.GetAttemptId()
	template, err := roles.Load(a.lease.GetRole())
	if err != nil {
		slog.Warn("could not load the result template", "attempt", id)
		return r.endAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
	}
	if err := template.Validate(result.GetBody(), roles.Context{}); err != nil {
		slog.Warn("invalid read-only result", "attempt", id)
		return r.endAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
	}
	result, files := r.screenResultFiles(a, template, result)
	if result.GetOutcome() != string(measures.OutcomeDone) {
		return r.saveEndedAttempt(a, result)
	}
	var worker struct {
		Status string
		Need   struct{ Kind string }
	}
	if err := json.Unmarshal(result.GetBody(), &worker); err != nil {
		slog.Warn("invalid read-only result status or need", "attempt", id)
		return r.saveEndedAttempt(a, deliveryResult(result, measures.OutcomeFailed, ""))
	}
	if len(files) != 0 {
		// A crash before saving the ended attempt decodes and collects again.
		// The attempt and round key keeps one copy.
		if err := r.recordRoundFilesLocked(id, 1, files); err != nil {
			return err
		}
	}
	if worker.Status == "stopped" {
		result = deliveryResult(result, measures.OutcomeStopped, worker.Need.Kind)
	}
	return r.saveEndedAttempt(a, result)
}

// screenResultFiles screens a validated document before collecting its files.
// A failure returns a failed result ready to save, with no files to record.
func (r *Runner) screenResultFiles(a *attempt, template *roles.Template, result *apiv1.AttemptResult) (*apiv1.AttemptResult, map[string][]byte) {
	result, valid := r.screenResult(a, result)
	if !valid {
		return result, nil
	}
	files, err := r.collectFiles(a, template, result.GetBody())
	if err != nil {
		return deliveryResult(result, measures.OutcomeFailed, ""), nil
	}
	return result, files
}

// collectFiles reads and screens a validated result's files with mu held.
// The caller decides when and under which round to record them.
func (r *Runner) collectFiles(a *attempt, template *roles.Template, body []byte) (map[string][]byte, error) {
	entries := template.Files()
	if len(entries) == 0 {
		return nil, nil
	}
	id := a.lease.GetAttemptId()
	out := r.layout.outDir(a.lease.GetWorkItem(), id)
	files := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		data, err := readResultFile(filepath.Join(out, entry.File), entry.Cap())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			slog.Warn("could not read a regular result file", "attempt", id, "file", entry.File)
			return nil, err
		}
		files[entry.File] = data
	}
	if err := template.ValidateFiles(body, files); err != nil {
		var invalid *roles.Invalid
		if errors.As(err, &invalid) {
			for _, problem := range invalid.Problems {
				slog.Warn("invalid result file presence or content", "attempt", id, "file", problem.Path)
			}
		}
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}
	patterns, err := a.signIn.patterns()
	if err != nil {
		slog.Warn("could not scan result files for model sign-in", "attempt", id, "files", slices.Sorted(maps.Keys(files)))
		return nil, err
	}
	matched := false
	for _, entry := range entries {
		matches := scanText(patterns, files[entry.File])
		r.recordSignInMatches(a, credentialResult, entry.File, matches)
		matched = matched || len(matches) != 0
	}
	if matched {
		return nil, errors.New("model sign-in in result files")
	}
	return files, nil
}

func readResultFile(path string, maxChars int) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("result file is not regular")
	}
	// One extra byte makes a file over the byte limit fail validation
	// instead of accepting a prefix. The cap itself counts characters.
	return io.ReadAll(io.LimitReader(file, int64(utf8.UTFMax*maxChars)+1))
}
