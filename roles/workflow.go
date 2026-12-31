package roles

import (
	"strings"

	"github.com/katl-dev/orchestrator/field"
)

const operatorWorkflowLimit = 16384

// OperatorWorkflow is the shared workflow result group. Decode it from a
// validated result before rendering.
type OperatorWorkflow struct {
	Start    string `json:"start"`
	Commands string `json:"commands"`
	Progress string `json:"progress"`
	Errors   string `json:"errors"`
	End      string `json:"end"`
}

// Validate checks a typed workflow at the filing boundary using the same
// rules as role results.
func (w OperatorWorkflow) Validate(kind string) error {
	group := document{
		"start":    w.Start,
		"commands": w.Commands,
		"progress": w.Progress,
		"errors":   w.Errors,
		"end":      w.End,
	}
	if problems := checkWorkflow(group, kind, "workflow", true); len(problems) != 0 {
		return &Invalid{Problems: problems}
	}
	return nil
}

// Markdown renders a validated workflow for an issue body.
func (w OperatorWorkflow) Markdown() string {
	quote := func(text string) string {
		prose, _ := field.NewProse(text, field.ProseCap)
		// Quoting every line confines headings and unclosed fences to the
		// explanation, with a blank line before the next fixed heading.
		return "> " + strings.ReplaceAll(prose.Markdown(), "\n", "\n> ")
	}
	return "**Intended operator workflow**\n\n" +
		"**Starting state**\n\n" + quote(w.Start) + "\n\n" +
		"**Commands**\n\n" + field.CodeBlock(w.Commands) + "\n\n" +
		"**What the operator sees**\n\n" + quote(w.Progress) + "\n\n" +
		"**Errors and recovery**\n\n" + quote(w.Errors) + "\n\n" +
		"**End state**\n\n" + quote(w.End) + "\n\n"
}
