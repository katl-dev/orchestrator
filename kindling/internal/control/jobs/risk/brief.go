package risk

import (
	"context"
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

func (j *Job) brief(ctx context.Context, o issue.Snapshot) (string, error) {
	text, err := j.text.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	return text + fmt.Sprintf("\n# Task\n\nJudge the change pull request #%d makes for this issue. It is in /launch/diff.patch, and /work holds its head, read-only.\n", o.PR.Number), nil
}
