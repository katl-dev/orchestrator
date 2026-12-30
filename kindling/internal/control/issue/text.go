package issue

import (
	"strings"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/field"
)

func Neutralise(s string) string {
	return field.Neutralise(s)
}

func OneLine(s string, n int) string {
	line := []rune(strings.Join(strings.Fields(s), " "))
	if len(line) > n {
		return string(line[:n-1]) + "…"
	}
	return string(line)
}

// TruncateBytes caps the prefix at n bytes before adding an ellipsis.
func TruncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func ShortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
