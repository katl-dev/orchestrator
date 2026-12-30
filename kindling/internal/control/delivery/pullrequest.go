package delivery

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Open opens or updates the pull request of issue n for the delivery that the
// facts show on its branch, with the text that delivery recorded.
func (d *Deliverer) Open(ctx context.Context, n int, o decide.Facts) error {
	head := o.BranchHead
	var title, summary string
	var kept issue.KeptPR
	a := o.PendingKeptUpdate()
	if a != nil {
		head, kept = a.Head, issue.KeptPR{Number: o.PR.Number, Head: a.Head}
	} else {
		a = o.Ledger.LastAuthor(o.AuthorRole()) // the delivery that holds the branch
	}
	if a != nil && a.KeptPRSummary != nil {
		title, summary = a.KeptPRTitle, *a.KeptPRSummary
	}
	// Older records hold no text, so the commit supplies the title.
	if title == "" {
		msg, err := d.GitHub.CommitMessage(ctx, head)
		if err != nil {
			return err
		}
		title = author.PRTitle(msg)
	}
	return d.ensurePR(ctx, n, nil, title, summary, kept)
}

// ensurePR opens the branch's pull request as a draft, or updates the open one.
// It looks the pull request up by branch first, so a repeat finds it. When
// applying a plan to a kept PR, the checked head and PR number must still
// match. Its title and body are observed again before a future reconcile can
// review or merge the checked head.
func (d *Deliverer) ensurePR(ctx context.Context, n int, step Step, title, summary string, kept issue.KeptPR) error {
	defer step.show(UpdatingGitHub)()
	body := issue.DeliveryPRBody(n, summary)
	pr, err := d.GitHub.PRForBranch(ctx, issue.BranchName(n))
	if err != nil {
		return err
	}
	if kept.Number != 0 {
		if pr == nil || pr.State != "open" || pr.Number != kept.Number || pr.Head.SHA != kept.Head {
			return fmt.Errorf("PR #%d is not open at the checked replacement head %s", kept.Number, issue.ShortSHA(kept.Head))
		}
		if pr.Title == title && strings.TrimSpace(pr.Body) == strings.TrimSpace(body) {
			return nil
		}
	}
	if pr != nil && pr.State == "open" {
		return d.GitHub.EditPR(ctx, pr.Number, title, body)
	}
	_, err = d.GitHub.CreatePR(ctx, issue.BranchName(n), d.DefaultBranch(), title, body, true)
	return err
}

// Merge squash-merges issue n's pull request at its observed head, taking it
// out of draft first. It reports whether the merge was requested: a requested
// merge may have landed even when an error is returned, so the caller must
// observe again before another merge.
func (d *Deliverer) Merge(ctx context.Context, n int, pr *github.PR) (requested bool, err error) {
	if err := d.ready(ctx, pr); err != nil {
		return false, err
	}
	msg, err := d.GitHub.CommitMessage(ctx, pr.Head.SHA)
	if err != nil {
		return false, err
	}
	title, body := author.SquashMessage(msg, n, pr.Number)
	return true, d.GitHub.Merge(ctx, pr.Number, pr.Head.SHA, title, body)
}

// Enqueue adds the pull request to the merge queue at its observed head, taking
// it out of draft first. The caller observed it as not queued. After a lost
// response the next observation shows it queued, and GitHub refuses a
// duplicate entry.
func (d *Deliverer) Enqueue(ctx context.Context, pr *github.PR) error {
	if err := d.ready(ctx, pr); err != nil {
		return err
	}
	return d.GitHub.Enqueue(ctx, pr.Number, pr.Head.SHA)
}

func (d *Deliverer) ready(ctx context.Context, pr *github.PR) error {
	if !pr.Draft {
		return nil
	}
	return d.GitHub.MarkReady(ctx, pr.Number)
}
