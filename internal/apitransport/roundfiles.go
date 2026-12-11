package apitransport

import (
	"strings"
	"unicode/utf8"
)

// ValidRoundFileName reports whether name is a single path component that a
// protobuf string can carry. The control plane refuses any other name, so the
// runner checks it before it keeps a round's files.
func ValidRoundFileName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00") && utf8.ValidString(name)
}
