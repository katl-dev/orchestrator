package apitransport

import "strings"

// ValidRoundFileName reports whether name is a single path component. The
// control plane refuses any other name, so the runner checks it before it
// keeps a round's files.
func ValidRoundFileName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}
