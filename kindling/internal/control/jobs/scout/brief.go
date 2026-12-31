package scout

import (
	"context"
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// brief briefs a scout of the PR head. A nil changes means there is no earlier
// report the head descends from.
func (j ordered) brief(ctx context.Context, o issue.Snapshot, marks []gitws.Mark, diff string, changes *string) (string, map[string]string, error) {
	text, err := j.text.IssueText(ctx, o)
	if err != nil {
		return "", nil, err
	}
	b := brief.New(text)
	b.Task("Scout pull request #%d for competing routes to the decisions its change reaches. /work is the read-only head.", o.PR.Number)
	if j.Line != "" {
		b.Task("Search for what this finding identified as missing from the report.")
		b.Task("%s", j.Line)
	}
	b.File("diff.patch", diff, "shows what the change adds against the merge base.")
	if changes != nil {
		b.File("changes.patch", *changes, "holds the changes since the last scout report.")
	}
	b.Plan(o.Plan)
	b.ReviewOwnership(o.Ledger.Ownership(o.PR.Head.SHA))
	if len(marks) > 0 {
		recorded := make([]string, len(marks))
		for i, m := range marks {
			recorded[i] = fmt.Sprintf("%s:%d: %s", m.Path, m.Line, m.Text)
		}
		b.Section("Duplication markers for search")
		b.List(recorded)
	}
	text, files := b.Turn()
	return text, files, nil
}
