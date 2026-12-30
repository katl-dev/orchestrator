package recheck

import (
	"context"
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// brief asks whether the review holds for the rebased head. reviewed and
// current are the change before and after, and interdiff how they differ.
func (j *Job) brief(ctx context.Context, o issue.Snapshot, reviewed, current, interdiff string) (string, map[string]string, error) {
	text, err := j.text.IssueText(ctx, o)
	if err != nil {
		return "", nil, err
	}
	b := brief.New(text)
	b.Task(`Pull request #%d implements this issue. Its head %s was reviewed with the
verdict below. Kindling has since rebased it onto the default branch as %s,
which /work holds read-only, and a cheap model resolved conflicts or fixed the
build on the way. Decide whether the review still holds for the new head.`, o.PR.Number, issue.ShortSHA(o.Review.Head), issue.ShortSHA(o.PR.Head.SHA))
	b.File("reviewed.patch", reviewed, "is the change as reviewed.")
	b.File("current.patch", current, "is the change now.")
	b.File("interdiff.patch", interdiff, "shows how the two patches differ, with line numbers and\nblob hashes removed. Start from it.")
	b.Section(fmt.Sprintf("The review of %s: %s", issue.ShortSHA(o.Review.Head), o.Review.Verdict))
	b.Review(o.Review)
	text, files := b.Turn()
	return text, files, nil
}
