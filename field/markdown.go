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

// CodeSpan renders literal single-line text in Markdown.
func CodeSpan(value string) string {
	delimiter := backtickFence(value, 1)
	if strings.HasPrefix(value, "`") || strings.HasSuffix(value, "`") ||
		(strings.HasPrefix(value, " ") && strings.HasSuffix(value, " ") && strings.TrimSpace(value) != "") {
		value = " " + value + " "
	}
	return delimiter + value + delimiter
}

// CodeBlock renders literal text in a fenced Markdown block.
func CodeBlock(value string) string {
	fence := backtickFence(value, 3)
	return fence + "\n" + value + "\n" + fence
}

// OpenFence reports the byte offset of the opener line and the delimiter
// needed to close a top-level Markdown fence still open at the end of s.
func OpenFence(s string) (start int, closing string, open bool) {
	for offset := 0; offset < len(s); {
		end := strings.IndexAny(s[offset:], "\r\n")
		if end < 0 {
			end = len(s)
		} else {
			end += offset
		}
		lineStart := offset
		line := s[offset:end]
		offset = end + 1
		if end+1 < len(s) && s[end] == '\r' && s[end+1] == '\n' {
			offset++
		}

		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed) > 3 || len(trimmed) < 3 {
			continue
		}
		marker := trimmed[:1]
		if marker != "`" && marker != "~" {
			continue
		}
		rest := strings.TrimLeft(trimmed, marker)
		delimiter := trimmed[:len(trimmed)-len(rest)]
		if closing != "" {
			if strings.HasPrefix(delimiter, closing) && strings.Trim(rest, " \t") == "" {
				closing = ""
			}
			continue
		}
		if len(delimiter) >= 3 && (marker == "~" || !strings.Contains(rest, "`")) {
			start, closing = lineStart, delimiter
		}
	}
	if closing == "" {
		return 0, "", false
	}
	return start, closing, true
}

func backtickFence(value string, minimum int) string {
	run, width := 0, minimum
	for _, c := range value {
		if c == '`' {
			run++
			width = max(width, run+1)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", width)
}
