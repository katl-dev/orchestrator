package risk

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

func (j *Job) brief(ctx context.Context, o issue.Snapshot, diff string) (string, map[string]string, error) {
	text, err := j.text.IssueText(ctx, o)
	if err != nil {
		return "", nil, err
	}
	b := brief.New(text)
	b.Task("Judge the change pull request #%d makes for this issue. /work holds its head, read-only.", o.PR.Number)
	b.File("diff.patch", diff, "holds that change.")
	text, files := b.Turn()
	return text, files, nil
}
