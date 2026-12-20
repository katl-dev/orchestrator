package spread

import (
	"slices"

	"github.com/katl-dev/orchestrator/gitdiff"
)

// Class is a mutually exclusive path class.
type Class string

const (
	Other Class = "other"
	Code  Class = "code"
	Tests Class = "tests"
	Docs  Class = "documentation"
)

// Classify resolves overlapping membership in the configured path groups.
func Classify(code, tests, docs bool) Class {
	switch {
	case tests:
		return Tests
	case docs:
		return Docs
	case code:
		return Code
	default:
		return Other
	}
}

type ChangedPath struct {
	Path  string
	Class Class
}

// ChangedPaths reads the distinct paths between two pinned trees. It includes
// paths without text evidence, and both sides of renames.
func ChangedPaths(git func(...string) ([]byte, error), from, to string, classify func(string) Class) ([]ChangedPath, error) {
	paths, err := gitdiff.Paths(git, from, to)
	if err != nil {
		return nil, err
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	changed := make([]ChangedPath, 0, len(paths))
	for _, path := range paths {
		changed = append(changed, ChangedPath{Path: path, Class: classify(path)})
	}
	return changed, nil
}
