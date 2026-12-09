package field

import (
	"regexp"
	"strings"
)

const (
	commentOpener  = "<!--"
	zeroWidthSpace = "\u200b"
)

var (
	mentionRE   = regexp.MustCompile(`@([A-Za-z0-9])`)
	closingRE   = regexp.MustCompile(`(?i)\b(close[sd]?|fix(?:e[sd])?|resolve[sd]?)(\s*:?\s+)([^\s\x{200b}]*#\d|https?://(?:www\.)?github\.com/[^/\s]+/[^/\s]+/(?:issues|pull)/\d+|GH-\d+)`)
	crossRepoRE = regexp.MustCompile(`([A-Za-z0-9-]+/[A-Za-z0-9_.-]+#)([0-9])`)
)

// HasClosingReference reports whether a closing keyword precedes a reference.
func HasClosingReference(s string) bool { return closingRE.MatchString(s) }

// Neutralise breaks mentions, closing references, cross-repository shorthand,
// and HTML comment openers in Markdown posted by the App.
func Neutralise(s string) string {
	s = closingRE.ReplaceAllString(s, "$1$2"+zeroWidthSpace+"$3")
	s = crossRepoRE.ReplaceAllString(s, "$1"+zeroWidthSpace+"$2")
	s = mentionRE.ReplaceAllString(s, "@"+zeroWidthSpace+"$1")
	return strings.ReplaceAll(s, commentOpener, "&lt;!--")
}
