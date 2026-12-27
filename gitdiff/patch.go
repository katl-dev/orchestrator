package gitdiff

// Patch reads a zero-context diff between two pinned trees, restricted to the
// given pathspecs (all paths if none). Fixed options keep renames as deletions
// and additions and disable external diff drivers and textconv. Binary and
// gitlink changes supply no text hunks.
func Patch(git func(...string) ([]byte, error), from, to string, pathspecs ...string) (string, error) {
	return patch(git, from, to, pathspecs, "--no-renames")
}

// TextPatch is like Patch but forces binary changes to yield text hunks for
// callers that only map line ranges.
func TextPatch(git func(...string) ([]byte, error), from, to string, pathspecs ...string) (string, error) {
	return patch(git, from, to, pathspecs, "--no-renames", "--text")
}

// PatchWithRenames compares the whole trees so a detected rename contributes
// only edits within the moved file.
func PatchWithRenames(git func(...string) ([]byte, error), from, to string) (string, error) {
	return patch(git, from, to, nil, "--find-renames")
}

func patch(git func(...string) ([]byte, error), from, to string, pathspecs []string, options ...string) (string, error) {
	args := append([]string{"diff", "-U0", "--inter-hunk-context=0"}, options...)
	args = append(args,
		"--no-ext-diff", "--no-textconv", "--no-color", "--no-relative", "--ignore-submodules=all",
		"--diff-algorithm=myers", "--indent-heuristic",
		"--src-prefix=a/", "--dst-prefix=b/", "--output-indicator-new=+",
		"--output-indicator-old=-", "--output-indicator-context= ",
	)
	args = append(args, from, to, "--")
	out, err := git(append(args, pathspecs...)...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// BlobPatch compares two pinned blobs directly, with the same options as
// Patch. Its hunk paths are object IDs; callers supply the tree paths.
func BlobPatch(git func(...string) ([]byte, error), oldBlob, newBlob string) (string, error) {
	return Patch(git, oldBlob, newBlob)
}
