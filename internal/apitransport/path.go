package apitransport

import (
	"strings"
	"unicode/utf8"
)

// ValidPathComponent reports whether name is a single plain path component
// that a protobuf string can carry.
func ValidPathComponent(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00") && utf8.ValidString(name)
}
