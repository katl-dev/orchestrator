// Package gitdiff reads changed paths between Git trees.
package gitdiff

import "strings"

// Paths lists paths changed between the tree-ish values from and to. The git
// callback must return stdout exactly as written. A rename lists both paths.
// With no pathspecs, Paths lists every changed path.
func Paths(git func(args ...string) ([]byte, error), from, to string, pathspecs ...string) ([]string, error) {
	args := append([]string{"diff-tree", "-r", "--no-renames", "--name-only", "-z", from, to, "--"}, pathspecs...)
	out, err := git(args...)
	if err != nil {
		return nil, err
	}
	var paths []string
	for path := range strings.SplitSeq(string(out), "\x00") {
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths, nil
}
