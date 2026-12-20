package gitdiff

// Patch reads a zero-context text diff between two pinned trees. Fixed
// options keep renames as deletions and additions and disable external diff
// drivers and textconv. Binary and gitlink changes supply no text hunks.
func Patch(git func(...string) ([]byte, error), from, to string) (string, error) {
	out, err := git("diff", "-U0", "--inter-hunk-context=0", "--no-renames",
		"--no-ext-diff", "--no-textconv", "--no-color", "--no-relative", "--ignore-submodules=all",
		"--diff-algorithm=myers", "--indent-heuristic",
		"--src-prefix=a/", "--dst-prefix=b/", "--output-indicator-new=+",
		"--output-indicator-old=-", "--output-indicator-context= ", from, to, "--")
	if err != nil {
		return "", err
	}
	return string(out), nil
}
