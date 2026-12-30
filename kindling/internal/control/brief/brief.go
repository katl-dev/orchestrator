// Package brief owns how a brief is laid out: the issue, the task, the files
// attached in /launch and then the record sections, their heading levels and
// the blank lines between blocks. It also owns how records are put into a
// brief, with the headings of their sections. Whoever writes a brief owns the
// rest of its wording, which sections it has and their order. Text that
// comments or other displays also carry is rendered by the package that owns
// the record, and only placed here.
//
// It may import control/issue, control/ledger, control/answers and the leaf
// packages they use. None of those, nor anything they import, may import it.
// It never imports a package below it.
package brief

import (
	"fmt"
	"slices"
	"strings"
)

// Brief is one brief being written.
type Brief struct {
	preamble []string
	task     []string
	attached []string
	sections []string
	files    map[string]string
}

// New starts a brief that opens with the issue's text. A brief of no issue, or
// one that is still to be given the issue's text, starts with "".
func New(issue string) *Brief {
	b := &Brief{files: map[string]string{}}
	b.Issue("%s", issue)
	return b
}

// Issue adds a block of what precedes the task: the issue and what was said
// about it.
func (b *Brief) Issue(format string, args ...any) {
	b.preamble = appendBlock(b.preamble, fmt.Sprintf(format, args...))
}

// Preamble returns what precedes the task, for New.
func (b *Brief) Preamble() string {
	return strings.Join(b.preamble, "\n\n")
}

// Task adds a paragraph to the task.
func (b *Brief) Task(format string, args ...any) {
	b.task = appendBlock(b.task, fmt.Sprintf(format, args...))
}

// File attaches content as /launch/name and describes it in a paragraph that
// starts with that path, so that the brief names every file the turn gets.
func (b *Brief) File(name, content, format string, args ...any) {
	b.files[name] = content
	b.attached = appendBlock(b.attached, "/launch/"+name+" "+fmt.Sprintf(format, args...))
}

// Section starts a record section.
func (b *Brief) Section(title string) {
	b.sections = append(b.sections, "## "+title)
}

// Subsection starts a part of the current section.
func (b *Brief) Subsection(format string, args ...any) {
	b.sections = append(b.sections, "### "+fmt.Sprintf(format, args...))
}

// Text adds a paragraph to the current section. Empty text adds nothing.
func (b *Brief) Text(format string, args ...any) {
	b.sections = appendBlock(b.sections, fmt.Sprintf(format, args...))
}

// List adds a bulleted list to the current section.
func (b *Brief) List(items []string) {
	if len(items) > 0 {
		b.sections = append(b.sections, "- "+strings.Join(items, "\n- "))
	}
}

// Turn returns the brief and the files it describes, by name in /launch.
func (b *Brief) Turn() (text string, files map[string]string) {
	blocks := slices.Concat(b.preamble, []string{"# Task"}, b.task)
	if len(b.attached) > 0 {
		blocks = append(blocks, "## Attached files")
		blocks = append(blocks, b.attached...)
	}
	blocks = append(blocks, b.sections...)
	return strings.Join(blocks, "\n\n") + "\n", b.files
}

// appendBlock keeps blocks free of the newlines that would double the blank
// line between them.
func appendBlock(blocks []string, block string) []string {
	if block = strings.Trim(block, "\n"); block != "" {
		blocks = append(blocks, block)
	}
	return blocks
}
