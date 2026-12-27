package field

import (
	"iter"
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

// MarkdownLine holds a line with its terminator and starting byte offset.
// Fence is the opening delimiter on every line of a top-level fenced block,
// including the lines marked Opener and Closer. Outside a block it is empty.
type MarkdownLine struct {
	Text           string
	Start          int
	Fence          string
	Opener, Closer bool
}

// MarkdownLines splits s at LF, CRLF, or CR and tracks top-level fenced blocks.
func MarkdownLines(s string) iter.Seq[MarkdownLine] {
	return func(yield func(MarkdownLine) bool) {
		var fence string
		for start := 0; start < len(s); {
			end := strings.IndexAny(s[start:], "\r\n")
			next := len(s)
			if end < 0 {
				end = len(s)
			} else {
				end += start
				next = end + 1
				if next < len(s) && s[end] == '\r' && s[next] == '\n' {
					next++
				}
			}

			line := MarkdownLine{Text: s[start:next], Start: start, Fence: fence}
			content := s[start:end]
			trimmed := strings.TrimLeft(content, " ")
			if len(content)-len(trimmed) <= 3 && len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
				marker := trimmed[:1]
				rest := strings.TrimLeft(trimmed, marker)
				delimiter := trimmed[:len(trimmed)-len(rest)]
				if fence != "" {
					if strings.HasPrefix(delimiter, fence) && strings.Trim(rest, " \t") == "" {
						line.Closer = true
						fence = ""
					}
				} else if len(delimiter) >= 3 && (marker == "~" || !strings.Contains(rest, "`")) {
					line.Opener = true
					line.Fence = delimiter
					fence = delimiter
				}
			}
			if !yield(line) {
				return
			}
			start = next
		}
	}
}

// OpenFence reports the byte offset of the opener line and the delimiter
// needed to close a top-level Markdown fence still open at the end of s.
func OpenFence(s string) (start int, closing string, open bool) {
	for line := range MarkdownLines(s) {
		if line.Opener {
			start, closing = line.Start, line.Fence
		} else if line.Closer {
			start, closing = 0, ""
		}
	}
	return start, closing, closing != ""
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
