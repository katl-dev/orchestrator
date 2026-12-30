package answers

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
)

// MaxRangeLines bounds the code one cited range may hold.
const MaxRangeLines = 40

// LocationSchema is the schema of a line a result cites.
const LocationSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["path", "line"],
  "properties": {"path": {"type": "string"}, "line": {"type": "integer"}}
}`

// ValidRange reports whether r lies inside a file of that many lines and
// within MaxRangeLines.
func ValidRange(r issue.Range, lines int) bool {
	return filepath.IsLocal(r.Path) && r.Line >= 1 && r.Lines >= 1 && r.Lines <= MaxRangeLines && r.Line <= lines-r.Lines+1
}

// ValidLocation reports whether at is a line of a file whose length lines
// holds.
func ValidLocation(at issue.Location, lines map[string]int) bool {
	return filepath.IsLocal(at.Path) && at.Line >= 1 && at.Line <= lines[at.Path]
}

// SingleLine reports whether text is one line that says something.
func SingleLine(text string) bool {
	return strings.TrimSpace(text) != "" && !strings.ContainsAny(text, "\r\n")
}

// Decode takes a reply into result and reports whether there is one to
// validate, recording on rec why not.
func Decode(rec *issue.Attempt, run jobs.Reply, result any) bool {
	rec.Outcome, rec.Detail = run.Outcome, run.Detail
	if rec.Outcome != "" {
		return false
	}
	if err := json.Unmarshal(run.Result, result); err != nil {
		rec.Outcome, rec.Detail = issue.OutcomeFailed, "result does not match the schema: "+err.Error()
		return false
	}
	return true
}

// BlobReader reads a file at a revision.
type BlobReader interface {
	BlobLines(ctx context.Context, rev, path string) ([]string, bool, error)
}

// HeadLines memoizes reads during validation and retains the first git error.
type HeadLines struct {
	Git      BlobReader
	Ctx      context.Context
	Rev      string
	Counts   map[string]int
	Contents map[string][]string // retained for decisions that validate or record line text
	Err      error
}

func (h *HeadLines) Read(path string) {
	if _, ok := h.Counts[path]; ok || h.Err != nil {
		return
	}
	lines, _, err := h.Git.BlobLines(h.Ctx, h.Rev, path)
	h.Err = err
	h.Counts[path] = len(lines)
	if h.Contents != nil {
		h.Contents[path] = lines
	}
}

func (h *HeadLines) Line(path string, line int) (string, bool) {
	h.Read(path)
	lines := h.Contents[path]
	if line < 1 || line > len(lines) {
		return "", false
	}
	return strings.TrimSuffix(lines[line-1], "\n"), true
}
