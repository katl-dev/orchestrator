package scout

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

func (j ordered) brief(ctx context.Context, o issue.Snapshot, marks []gitws.Mark, haveChanges bool) (string, error) {
	text, err := j.text.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, "\n# Task\n\nScout pull request #%d for existing code that does what its change adds. /work is the read-only head. /launch/diff.patch shows what the change adds against the merge base.\n", o.PR.Number)
	if haveChanges {
		b.WriteString("The changes since the last scout report are in /launch/changes.patch.\n")
	}
	if j.Line != "" {
		fmt.Fprintf(&b, "\nSearch for what this finding identified as missing from the report.\n\n%s\n", j.Line)
	}
	if len(marks) > 0 {
		b.WriteString("\n## Recorded duplications\n\n")
		for _, m := range marks {
			fmt.Fprintf(&b, "%s:%d: %s\n", m.Path, m.Line, m.Text)
		}
	}
	return b.String(), nil
}
