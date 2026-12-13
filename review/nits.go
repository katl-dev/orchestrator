package review

import (
	"fmt"
	"strconv"
	"strings"
)

// LineEdit describes a nit's edit in a file. A nil Text means an insertion.
type LineEdit struct {
	Path    string
	Text    *string
	Replace []string
}

// CheckNitDiff checks that a git diff -U0 uses only listed removals and
// replacements. Each listed line can match once, regardless of line number.
func CheckNitDiff(diff string, edits []LineEdit) error {
	type fileLine struct{ path, text string }
	removed, added := map[fileLine]int{}, map[fileLine]int{}
	for _, edit := range edits {
		if edit.Text != nil {
			removed[fileLine{edit.Path, strings.TrimSpace(*edit.Text)}]++
		}
		for _, line := range edit.Replace {
			added[fileLine{edit.Path, strings.TrimSpace(line)}]++
		}
	}

	var fileHeader, oldPath, newPath string
	inHunk := false
	for diff != "" {
		var line string
		line, diff, _ = strings.Cut(diff, "\n")
		switch {
		case strings.HasPrefix(line, "diff --git "):
			fileHeader = strings.TrimPrefix(line, "diff --git ")
			oldPath, newPath, inHunk = "", "", false
		case strings.HasPrefix(line, "@@ "):
			if oldPath == "" || newPath == "" {
				return fmt.Errorf("%s: missing file headers for hunk %q", fileHeader, line)
			}
			inHunk = true
		case inHunk && line == `\ No newline at end of file`:
			continue
		case inHunk && (strings.HasPrefix(line, "-") || strings.HasPrefix(line, "+")):
			path, remaining := oldPath, removed
			if line[0] == '+' {
				path, remaining = newPath, added
			}
			key := fileLine{path, strings.TrimSpace(line[1:])}
			if remaining[key] == 0 {
				return fmt.Errorf("%s: unlisted diff line %q", path, line)
			}
			remaining[key]--
		case inHunk:
			return fmt.Errorf("%s: expected a zero-context diff, got %q", oldPath, line)
		case strings.HasPrefix(line, "index "):
			continue
		case strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "+++ "):
			prefix, path := "a/", &oldPath
			if line[0] == '+' {
				prefix, path = "b/", &newPath
			}
			*path = DiffHeaderPath(line[4:], prefix)
			if *path == "" {
				return fmt.Errorf("%s: unsupported file header %q", fileHeader, line)
			}
		default:
			// Renames, copies, mode changes and binary patches have no listed lines to match.
			return fmt.Errorf("%s: unsupported file change %q", fileHeader, line)
		}
	}
	return nil
}

// DiffHeaderPath reads a path from a Git file header after its "--- " or
// "+++ " marker, and returns empty for a header without the required prefix.
func DiffHeaderPath(header, prefix string) string {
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
