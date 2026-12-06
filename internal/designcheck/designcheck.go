// Package designcheck holds the designs under docs/design to the Documentation
// rules of AGENTS.md: a status line is one status word, and a design has no
// section for work tracking.
package designcheck

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// partOf is what may follow the status word on a design's first status line.
var partOf = regexp.MustCompile(`^ · Part of \[[^\]]+\]\([^)]+\)$`)

// forbiddenSections are the lowercased headings of sections that track work.
var forbiddenSections = map[string]bool{
	"implementation plan": true,
	"build order":         true,
	"open questions":      true,
	"open question":       true,
	"review findings":     true,
	"review finding":      true,
}

// statusWords returns the words listed as bullets under "## Status words" in
// the README, so the README stays their only owner.
func statusWords(readme []byte) ([]string, error) {
	var words []string
	inSection := false
	scanner := bufio.NewScanner(bytes.NewReader(readme))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") {
			inSection = strings.TrimSpace(line) == "## Status words"
			continue
		}
		if !inSection {
			continue
		}
		rest, ok := strings.CutPrefix(line, "- **")
		if !ok {
			continue
		}
		if word, _, ok := strings.Cut(rest, "**:"); ok && word != "" {
			words = append(words, word)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(words) == 0 {
		return nil, errors.New("no status words found under \"## Status words\" in docs/README.md")
	}
	return words, nil
}

// checkDesign returns one message per problem in the design, each prefixed
// with its file and line. Fenced code is skipped because designs quote
// templates whose lines only look like headings and status lines.
func checkDesign(name string, content []byte, words []string) []string {
	var problems []string
	report := func(n int, format string, args ...any) {
		problems = append(problems, fmt.Sprintf("docs/design/%s:%d: %s", name, n, fmt.Sprintf(format, args...)))
	}

	var fence string
	seenStatus := false
	scanner := bufio.NewScanner(bytes.NewReader(content))
	scanner.Buffer(nil, 1<<20)
	for n := 1; scanner.Scan(); n++ {
		trimmed := strings.TrimLeft(scanner.Text(), " \t")

		if fence != "" {
			if closesFence(trimmed, fence) {
				fence = ""
			}
			continue
		}
		if opener := fenceOpener(trimmed); opener != "" {
			fence = opener
			continue
		}

		if heading, ok := headingText(trimmed); ok {
			if forbiddenSections[strings.ToLower(heading)] {
				report(n, "section %q tracks work; work lives in issues", heading)
			}
			continue
		}

		value, ok := statusValue(trimmed)
		if !ok {
			continue
		}
		if !validStatus(value, words, !seenStatus) {
			report(n, "status line %q is not one status word (%s)", value, strings.Join(words, ", "))
		}
		seenStatus = true
	}
	return problems
}

// fenceOpener returns the run of backticks or tildes that opens a fenced code
// block, or "" when the line opens none.
func fenceOpener(trimmed string) string {
	for _, c := range []string{"`", "~"} {
		run := len(trimmed) - len(strings.TrimLeft(trimmed, c))
		if run >= 3 {
			return strings.Repeat(c, run)
		}
	}
	return ""
}

func closesFence(trimmed, opener string) bool {
	run := strings.TrimRight(trimmed, " \t")
	return len(run) >= len(opener) && strings.Trim(run, opener[:1]) == ""
}

// headingText returns the text of an ATX heading with its closing run of #
// removed.
func headingText(trimmed string) (string, bool) {
	level := len(trimmed) - len(strings.TrimLeft(trimmed, "#"))
	if level == 0 || level > 6 || len(trimmed) == level || trimmed[level] != ' ' {
		return "", false
	}
	text := strings.TrimSpace(trimmed[level:])
	text = strings.TrimSpace(strings.TrimRight(text, "#"))
	return text, true
}

// statusValue returns what follows "Status:" on a status line, ignoring
// leading and surrounding emphasis.
func statusValue(trimmed string) (string, bool) {
	trimmed = strings.TrimLeft(trimmed, "*_")
	if len(trimmed) < len("Status:") || !strings.EqualFold(trimmed[:len("Status:")], "Status:") {
		return "", false
	}
	return strings.Trim(trimmed[len("Status:"):], " \t*_"), true
}

// validStatus accepts one status word, and on a design's first status line
// also a word followed by the link to the north star.
func validStatus(value string, words []string, first bool) bool {
	for _, word := range words {
		if value == word {
			return true
		}
		if first {
			if rest, ok := strings.CutPrefix(value, word); ok && partOf.MatchString(rest) {
				return true
			}
		}
	}
	return false
}
