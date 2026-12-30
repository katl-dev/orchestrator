// Package brief owns how a brief is laid out: the issue, the task, the files
// attached in /launch and then the record sections, their heading levels and
// the blank lines between blocks. The job that writes a brief owns its wording,
// which sections it has and their order.
//
// It may import only the standard library.
package brief

import (
	"fmt"
	"strings"
)

// Brief is one brief being written.
type Brief struct {
	issue    string
	task     []string
	attached []string
	sections []string
	files    map[string]string
}

// New starts a brief that opens with the issue's text.
func New(issue string) *Brief {
	return &Brief{issue: issue, files: map[string]string{}}
}

// Task adds a paragraph to the task.
func (b *Brief) Task(format string, args ...any) {
	b.task = append(b.task, fmt.Sprintf(format, args...))
}

// File attaches content as /launch/name and describes it in a paragraph that
// starts with that path, so that the brief names every file the turn gets.
func (b *Brief) File(name, content, format string, args ...any) {
	b.files[name] = content
	b.attached = append(b.attached, "/launch/"+name+" "+fmt.Sprintf(format, args...))
}

// Section starts a record section.
func (b *Brief) Section(title string) {
	b.sections = append(b.sections, "## "+title)
}

// Subsection starts a part of the current section.
func (b *Brief) Subsection(format string, args ...any) {
	b.sections = append(b.sections, "### "+fmt.Sprintf(format, args...))
}

// Text adds a paragraph to the current section.
func (b *Brief) Text(format string, args ...any) {
	b.sections = append(b.sections, fmt.Sprintf(format, args...))
}

// List adds a bulleted list to the current section.
func (b *Brief) List(items []string) {
	if len(items) > 0 {
		b.sections = append(b.sections, "- "+strings.Join(items, "\n- "))
	}
}

// Record adds what write renders, which may bring headings of its own. A writer
// that writes nothing adds nothing.
func (b *Brief) Record(write func(*strings.Builder)) {
	var s strings.Builder
	write(&s)
	if block := strings.Trim(s.String(), "\n"); block != "" {
		b.sections = append(b.sections, block)
	}
}

// Turn returns the brief and the files it describes, by name in /launch.
func (b *Brief) Turn() (text string, files map[string]string) {
	blocks := []string{b.issue, "# Task"}
	blocks = append(blocks, b.task...)
	if len(b.attached) > 0 {
		blocks = append(blocks, "## Attached files")
		blocks = append(blocks, b.attached...)
	}
	blocks = append(blocks, b.sections...)
	for i := range blocks {
		blocks[i] = strings.Trim(blocks[i], "\n")
	}
	return strings.Join(blocks, "\n\n") + "\n", b.files
}
