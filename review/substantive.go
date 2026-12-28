package review

import (
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/review/pathclass"
)

// SubstantiveChangedPaths returns sorted code paths with a nonblank,
// noncomment addition or deletion between two pinned trees. Git represents
// moves as deletes and adds so both paths can contribute independently.
func SubstantiveChangedPaths(git func(...string) ([]byte, error), from, to string, classify func(string) pathclass.Class, comments []string) ([]string, error) {
	patch, err := gitdiff.Patch(git, from, to)
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	for hunk := range gitdiff.Hunks(patch) {
		for _, line := range hunk.Lines {
			var path string
			switch line[0] {
			case '-':
				path = hunk.Old.Path
			case '+':
				path = hunk.New.Path
			}
			if path == "" || paths[path] || classify(path) != pathclass.Code {
				continue
			}
			text := strings.TrimLeftFunc(line[1:], unicode.IsSpace)
			if text != "" && !slices.ContainsFunc(comments, func(prefix string) bool {
				return strings.HasPrefix(text, prefix)
			}) {
				paths[path] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(paths)), nil
}
