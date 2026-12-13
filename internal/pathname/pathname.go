package pathname

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Files in the attempt's output folder use their exact names, which must fit ext4.
const maxFileNameBytes = 255

// ValidComponent reports whether name is a single plain path component
// that is valid UTF-8.
func ValidComponent(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00") && utf8.ValidString(name)
}

// ValidateFile checks a filename for the attempt's output folder.
func ValidateFile(name string) error {
	if !ValidComponent(name) {
		return errors.New("expected a single plain path component")
	}
	if len(name) > maxFileNameBytes {
		return fmt.Errorf("%d bytes exceeds the %d byte limit", len(name), maxFileNameBytes)
	}
	return nil
}
