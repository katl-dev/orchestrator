// Package gitdiff reads changed paths between Git trees.
package gitdiff

import (
	"fmt"
	"path"
	"strings"
)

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

// Change records both sides of a raw tree change with rename detection off.
// A missing side has mode 000000 and a zero object ID.
type Change struct {
	Path, OldMode, NewMode, OldBlob, NewBlob, Status string
}

// Changes reads complete object IDs and modes from two pinned trees. Paths are
// NUL-delimited independently of the metadata, including for unusual names.
func Changes(git func(...string) ([]byte, error), from, to string) ([]Change, error) {
	out, err := git("diff-tree", "-r", "--no-renames", "--raw", "--no-abbrev", "-z", "--no-relative", "--ignore-submodules=none", from, to, "--")
	if err != nil {
		return nil, err
	}
	var changes []Change
	for rest := string(out); rest != ""; {
		header, tail, ok := strings.Cut(rest, "\x00")
		path, next, ended := strings.Cut(tail, "\x00")
		fields := strings.Fields(header)
		if !ok || !ended || path == "" || len(fields) != 5 || !strings.HasPrefix(fields[0], ":") {
			return nil, fmt.Errorf("invalid raw Git change %q", header)
		}
		changes = append(changes, Change{Path: path, OldMode: fields[0][1:], NewMode: fields[1], OldBlob: fields[2], NewBlob: fields[3], Status: fields[4]})
		rest = next
	}
	return changes, nil
}

// Inventory lists direct repository-relative file paths by directory in a pinned tree, including
// files unchanged by the diff. The root is represented by ".".
func Inventory(git func(...string) ([]byte, error), tree string) (map[string][]string, error) {
	out, err := git("ls-tree", "-r", "--full-tree", "-z", tree)
	if err != nil {
		return nil, err
	}
	dirs := map[string][]string{}
	for rest := string(out); rest != ""; {
		entry, next, ended := strings.Cut(rest, "\x00")
		metadata, name, ok := strings.Cut(entry, "\t")
		if !ended || !ok || name == "" || len(strings.Fields(metadata)) != 3 {
			return nil, fmt.Errorf("invalid Git tree entry %q", entry)
		}
		dir := path.Dir(name)
		dirs[dir] = append(dirs[dir], name)
		rest = next
	}
	return dirs, nil
}
