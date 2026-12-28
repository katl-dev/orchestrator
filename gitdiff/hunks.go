package gitdiff

import (
	"iter"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// hunkRE captures the start and optional count of each side of a hunk.
var hunkRE = regexp.MustCompile(`(?m)^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// WithoutHunkLocations removes line ranges from hunk headers.
func WithoutHunkLocations(diff string) string {
	return hunkRE.ReplaceAllString(diff, "@@")
}

// PatchLines visits lines with their hunk state. Within a hunk, even a line
// beginning with "+++ " is an addition rather than a file header.
func PatchLines(diff string) iter.Seq2[string, bool] {
	return func(yield func(string, bool) bool) {
		inHunk := false
		for line := range strings.SplitSeq(diff, "\n") {
			switch {
			case strings.HasPrefix(line, "diff --git "):
				inHunk = false
			case strings.HasPrefix(line, "@@ "):
				inHunk = true
			}
			if !yield(line, inHunk) {
				return
			}
		}
	}
}

// Range is a side of a hunk. An empty Path denotes /dev/null.
type Range struct {
	Path  string
	Line  int
	Lines int
}

// Hunk retains the original patch lines, including their diff markers.
type Hunk struct {
	Old, New Range
	Lines    []string
}

// Substantive reports whether text is nonempty after trimming leading Unicode
// whitespace and starts with none of the comment prefixes. The caller passes
// the line without its diff marker.
func Substantive(text string, comments []string) bool {
	text = strings.TrimLeftFunc(text, unicode.IsSpace)
	if text == "" {
		return false
	}
	for _, prefix := range comments {
		if strings.HasPrefix(text, prefix) {
			return false
		}
	}
	return true
}

// Hunks visits text hunks in patch order. Paths without text hunks, including
// binary and mode-only changes, must be obtained from Paths.
func Hunks(diff string) iter.Seq[Hunk] {
	return func(yield func(Hunk) bool) {
		var oldPath, newPath string
		var hunk Hunk
		active := false
		for line, inHunk := range PatchLines(diff) {
			switch {
			case strings.HasPrefix(line, "diff --git "), strings.HasPrefix(line, "@@ "):
				if active && !yield(hunk) {
					return
				}
				active = false
				if !inHunk {
					oldPath, newPath = "", ""
				} else if m := hunkRE.FindStringSubmatch(line); m != nil {
					hunk = Hunk{Old: hunkRange(oldPath, m[1], m[2]), New: hunkRange(newPath, m[3], m[4])}
					active = true
				}
			case !inHunk && strings.HasPrefix(line, "--- "):
				oldPath = HeaderPath(line[4:], "a/")
			case !inHunk && strings.HasPrefix(line, "+++ "):
				newPath = HeaderPath(line[4:], "b/")
			case active && line != "":
				hunk.Lines = append(hunk.Lines, line)
			}
		}
		if active {
			yield(hunk)
		}
	}
}

func hunkRange(path, line, length string) Range {
	start, _ := strconv.Atoi(line)
	count := 1
	if length != "" {
		count, _ = strconv.Atoi(length)
	}
	return Range{Path: path, Line: start, Lines: count}
}

// HeaderPath reads a path from a Git file header after its "--- " or
// "+++ " marker, and returns empty for a header without the required prefix.
func HeaderPath(header, prefix string) string {
	// Git terminates unquoted names containing spaces with a tab.
	header = strings.TrimSuffix(header, "\t")
	if strings.HasPrefix(header, "\"") {
		header, _ = strconv.Unquote(header)
	}
	if path, ok := strings.CutPrefix(header, prefix); ok {
		return path
	}
	return ""
}

// TranslateRange maps an old nonempty line range through ordered zero-context
// hunks. Replaced or removed old lines have no translated location.
func TranslateRange(line, count int, hunks []Hunk) (int, int, bool) {
	start, end := line, line+count
	for _, h := range hunks {
		at, after := h.Old.Line, h.Old.Line+h.Old.Lines
		if h.Old.Lines == 0 {
			at, after = at+1, after+1
		}
		switch {
		case after <= start:
			line += h.New.Lines - h.Old.Lines
		case at >= end:
			return line, count, true
		case h.Old.Lines == 0:
			count += h.New.Lines
		default:
			return 0, 0, false
		}
	}
	return line, count, true
}
