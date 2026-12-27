// Package field validates values from structured role results.
package field

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// These ceilings count Unicode code points in the supplied text.
const (
	LineCap    = 120
	ProseCap   = 4000
	FileCap    = 30000
	SubjectCap = 72
	BodyCap    = 4000
)

// Choice is a value declared by the result schema.
type Choice struct{ value string }

func NewChoice(v string, allowed []string) (Choice, error) {
	if !slices.Contains(allowed, v) {
		return Choice{}, fmt.Errorf("expected one of %q", allowed)
	}
	return Choice{value: v}, nil
}

func (c Choice) Value() string { return c.value }

// IssueRef identifies a known issue or pull request in the target repository.
type IssueRef struct{ number int }

func NewIssueRef(n int, exists func(int) bool) (IssueRef, error) {
	if n < 1 || exists == nil || !exists(n) {
		return IssueRef{}, fmt.Errorf("issue or pull request #%d does not exist in the target repository", n)
	}
	return IssueRef{number: n}, nil
}

func (r IssueRef) Number() int { return r.number }

// Location identifies a line in a file on the head being worked on.
type Location struct {
	path string
	line int
}

func NewLocation(path string, line int, lines func(string) (int, bool)) (Location, error) {
	if !fs.ValidPath(path) || path == "." || strings.ContainsRune(path, 0) {
		return Location{}, fmt.Errorf("expected a clean relative file path, got %q", path)
	}
	if line < 1 {
		return Location{}, fmt.Errorf("expected a positive line number, got %d", line)
	}
	if lines == nil {
		return Location{}, fmt.Errorf("no file line counts available for the head")
	}
	count, ok := lines(path)
	if !ok {
		return Location{}, fmt.Errorf("file %q is missing from the head", path)
	}
	if line > count {
		return Location{}, fmt.Errorf("line %d is outside %q with %d lines", line, path, count)
	}
	return Location{path: path, line: line}, nil
}

func (l Location) Path() string { return l.path }
func (l Location) Line() int    { return l.line }

// Line is single-line text that renders as neutralised Markdown.
type Line struct{ text string }

func NewLine(s string, max int) (Line, error) {
	if err := validateText(s, max, LineCap, ""); err != nil {
		return Line{}, err
	}
	return Line{text: s}, nil
}

func (l Line) Markdown() string { return Neutralise(l.text) }

// EditLine is one source line, including its original indentation.
type EditLine struct{ text string }

func NewEditLine(s string, max int) (EditLine, error) {
	if err := validateText(s, max, ProseCap, "\t"); err != nil {
		return EditLine{}, err
	}
	return EditLine{text: s}, nil
}

func (l EditLine) Markdown() string { return Neutralise(l.text) }

// Prose is text that renders as neutralised Markdown.
type Prose struct{ text string }

func NewProse(s string, max int) (Prose, error) {
	if err := validateText(s, max, ProseCap, "\n\t"); err != nil {
		return Prose{}, err
	}
	return Prose{text: s}, nil
}

func (p Prose) Markdown() string { return Neutralise(p.text) }

// File is text from a declared output file that renders as neutralised Markdown.
type File struct{ text string }

func NewFile(name string, declared []string, s string, max int) (File, error) {
	if !slices.Contains(declared, name) {
		return File{}, fmt.Errorf("file %q is not a declared output file", name)
	}
	if err := validateText(s, max, FileCap, "\n\t"); err != nil {
		return File{}, err
	}
	if strings.TrimSpace(s) == "" {
		return File{}, fmt.Errorf("expected text other than whitespace")
	}
	return File{text: s}, nil
}

func (f File) Markdown() string { return Neutralise(f.text) }

func validateText(s string, max, ceiling int, allowedControls string) error {
	if max < 1 || max > ceiling {
		return fmt.Errorf("max must be between 1 and %d", ceiling)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("expected valid UTF-8")
	}
	if utf8.RuneCountInString(s) > max {
		return fmt.Errorf("expected at most %d characters", max)
	}
	for _, r := range s {
		if unicode.IsControl(r) && !strings.ContainsRune(allowedControls, r) {
			return fmt.Errorf("control character %U is not allowed", r)
		}
	}
	return nil
}
