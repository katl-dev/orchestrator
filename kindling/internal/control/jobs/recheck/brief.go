package recheck

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

func (j *Job) brief(ctx context.Context, o issue.Snapshot) (string, error) {
	text, err := j.text.IssueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, `
# Task

Pull request #%d implements this issue. Its head %s was reviewed with the
verdict below. Kindling has since rebased it onto the default branch as %s,
which /work holds read-only, and a cheap model resolved conflicts or fixed the
build on the way. Decide whether the review still holds for the new head.

- /launch/reviewed.patch: the change as reviewed.
- /launch/current.patch: the change now.
- /launch/interdiff.patch: how the two patches differ, with line numbers and
  blob hashes removed. Start from it.

## The review of %s: %s
`, o.PR.Number, issue.ShortSHA(o.Review.Head), issue.ShortSHA(o.PR.Head.SHA), issue.ShortSHA(o.Review.Head), o.Review.Verdict)
	issue.WriteReview(&b, o.Review)
	return b.String(), nil
}
