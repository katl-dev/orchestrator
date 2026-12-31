package nits

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

func nitFileBound(patterns []string) string {
	if len(patterns) > 0 {
		return "the approved change or the implementer's configured paths"
	}
	return "the approved change"
}

// nitBrief asks for the listed nits of the approved head, within the allowed
// files.
func nitBrief(head string, allowed []string, findings []issue.Finding) string {
	b := brief.New("# Nit job")
	b.Task("/work holds the approved head %s. Make only the listed nits. Kindling keeps the existing commit message. Return an empty `follow_ups` list and null for `change`, `owners` and `repairs`. Kindling carries the existing account.", head)
	files := make([]string, len(allowed))
	for i, path := range allowed {
		files[i] = fmt.Sprintf("- %q", path)
	}
	b.Task("You may change only these files:\n%s", strings.Join(files, "\n"))
	b.Section("Listed nits")
	b.Text("Line numbers refer to the reviewed head.")
	for _, finding := range findings {
		if finding.Disposition != reviewpolicy.Nit {
			continue
		}
		b.Subsection("%s:%d", finding.Path, finding.Line)
		b.Text("%s", finding.Body)
		b.NitEdits(finding.Edits)
	}
	text, _ := b.Turn()
	return text
}
