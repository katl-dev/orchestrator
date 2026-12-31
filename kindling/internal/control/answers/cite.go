package answers

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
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
func ValidLocation(at ledger.Location, lines map[string]int) bool {
	return filepath.IsLocal(at.Path) && at.Line >= 1 && at.Line <= lines[at.Path]
}

// SingleLine reports whether text is one line that says something.
func SingleLine(text string) bool {
	return strings.TrimSpace(text) != "" && !strings.ContainsAny(text, "\r\n")
}

// Decode takes a reply into result and reports whether there is one to
// validate, recording on rec why not.
func Decode(rec *ledger.Attempt, run jobs.Reply, result any) bool {
	rec.Outcome, rec.Detail = run.Outcome, run.Detail
	if rec.Outcome != "" {
		return false
	}
	if err := json.Unmarshal(run.Result, result); err != nil {
		rec.Outcome, rec.Detail = ledger.OutcomeFailed, "result does not match the schema: "+err.Error()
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
	Contents map[string][]string // existing files only, when the caller needs their text
	Err      error
}

func (h *HeadLines) Read(path string) {
	if _, ok := h.Counts[path]; ok || h.Err != nil {
		return
	}
	lines, found, err := h.Git.BlobLines(h.Ctx, h.Rev, path)
	h.Err = err
	h.Counts[path] = len(lines)
	if h.Contents != nil && found {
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

// CurrentRange maps a cited range onto head and refuses one that grew past
// the scout limit.
func CurrentRange(shifts gitws.LineChanges, r issue.Range) (issue.Range, bool) {
	line, count, ok := gitdiff.TranslateRange(r.Line, r.Lines, shifts[r.Path])
	if !ok {
		return issue.Range{}, false
	}
	r.Line, r.Lines = line, count
	return r, r.Lines <= MaxRangeLines
}

// CurrentLocations maps cited lines onto head, dropping those that do not survive.
func CurrentLocations(shifts gitws.LineChanges, old []ledger.Location) []ledger.Location {
	var current []ledger.Location
	for _, at := range old {
		r, ok := CurrentRange(shifts, issue.Range{Path: at.Path, Line: at.Line, Lines: 1})
		if ok {
			current = append(current, ledger.Location{Path: r.Path, Line: r.Line})
		}
	}
	return current
}

// Excerpt returns the cited lines of a file at rev.
func Excerpt(ctx context.Context, git BlobReader, rev string, r issue.Range) (string, error) {
	lines, found, err := git.BlobLines(ctx, rev, r.Path)
	if err != nil {
		return "", err
	}
	if !found || !ValidRange(r, len(lines)) {
		return "", fmt.Errorf("range %s:%d (%d lines) is outside the file", r.Path, r.Line, r.Lines)
	}
	return strings.Join(lines[r.Line-1:r.Line-1+r.Lines], ""), nil
}
