package publish

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// MergeRequest asks the maintainer on issue n to approve pr, which changes the
// paths own of kindling's own, and records the request under its key. reviewer
// is the profile that approved the head, or empty. The comment names no head,
// so it stays true across rebases that keep the change.
func (p *Publisher) MergeRequest(ctx context.Context, n, pr int, request issue.Ready, reviewer string, own []string) error {
	approval := "approved"
	if reviewer != "" {
		approval = "approved by `" + reviewer + "`"
	}
	paths := make([]string, len(own))
	for i, p := range own {
		paths[i] = "`" + issue.Neutralise(p) + "`"
	}
	merge := fmt.Sprintf("Kindling closes #%d after the merge, once the issues the change drafts are filed.", n)
	body := fmt.Sprintf(`**This pull request changes kindling and is ready for your approval.** It is %s and green. It changes these paths of kindling's own: %s.

Kindling runs outside the sandbox, so a change to it needs your approval before it merges. Approve it with an approving review on this pull request, and kindling then merges it. Kindling keeps this pull request rebased, checked and reviewed meanwhile. A rebase that keeps the change keeps your approval and posts nothing here; a head whose change differs needs your approval again, which is asked for in a new comment.

To merge it yourself instead, squash-merge it:

    gh pr merge %d --repo %s --squash

%s For the change to take effect, stop kindling, rebuild it from the merged default branch as `+"`kindling/README.md`"+` says under "Running it", and start it again. To have it changed instead, request changes in a review, or say what to change in a comment on this pull request: either is taken as a change request and sent to the author.`, approval, strings.Join(paths, ", "), pr, p.Repo(), merge)
	return p.Record(ctx, n, func(d *issue.Document) {
		d.EditPR(pr, func(p *issue.PullRequestRecords) {
			issue.AddRecord(&p.MergeRequests, request, pr, issue.KeyMarker(issue.KindReady, request.Key()), body)
		})
	})
}
