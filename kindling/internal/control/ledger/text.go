package ledger

import (
	"strings"
	"time"
)

func OneLine(s string, n int) string {
	line := []rune(strings.Join(strings.Fields(s), " "))
	if len(line) > n {
		return string(line[:n-1]) + "…"
	}
	return string(line)
}

func TimeKey(t time.Time) string {
	return t.UTC().Format("20060102T150405.000000000Z")
}
