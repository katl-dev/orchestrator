package control

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// pullRequestUpdate is an issue.Update after which the loop opens or updates the
// issue's pull request.
type pullRequestUpdate interface {
	PullRequest() (issue.PullRequest, bool)
}

// The loop finds the interface by assertion, so a mismatch would only stop pull
// requests from opening.
var _ pullRequestUpdate = issue.Delivery{}

// pushPending makes the leased push that issue n's document has staged and
// settles it as landed. It does nothing without a staged push, or with one
// that has a saved error. It saves a push error only while ctx is live: a
// cancelled or timed-out push leaves no error, so a later pass may repeat it. A
// saved error means Git or GitHub answered, and the next pass settles from a
// fresh observation instead of repeating. The push is made from the mirror,
// which holds the commits of every worktree and outlives them.
func (s *Kindling) pushPending(ctx context.Context, j *attempt.Job, n int) error {
	doc, err := s.store.Load(n)
	if err != nil {
		return err
	}
	head, pending := doc.PendingHead()
	if !pending || doc.Push.Error != "" {
		return nil
	}
	restore := j.ShowStep("pushing")
	err = s.ws.Push(ctx, s.ws.Mirror(), issue.BranchName(n), doc.Push.Expected, head)
	restore()
	if err != nil {
		if ctx.Err() == nil {
			// Repeating this write only overwrites the pending push's error field.
			if storeErr := s.store.Edit(n, func(d *issue.Document) {
				if d.Push != nil {
					d.Push.Error = issue.TruncateBytes(err.Error(), 2000)
				}
			}); storeErr != nil {
				s.log.Error("record push error", "issue", n, "err", storeErr)
			}
		}
		return err
	}
	return s.settlePush(ctx, n, true)
}

// settlePush records whether the pending push reached the branch. Kept work
// that landed is dropped first, so a failed drop leaves the push pending and
// the next pass repeats the settlement. A repeat finds no ref.
func (s *Kindling) settlePush(ctx context.Context, n int, landed bool) error {
	if landed {
		doc, err := s.store.Load(n)
		if err != nil {
			return err
		}
		if head, pending := doc.PendingHead(); pending {
			// A rebase or an amendment can land while the ref holds a stopped
			// author's unfinished work, which only its own commit may clear.
			if err := s.ws.DropCommit(ctx, n, head); err != nil {
				return fmt.Errorf("drop delivered work: %w", err)
			}
		}
	}
	return s.store.Edit(n, func(d *issue.Document) {
		p := d.Push
		if p == nil {
			return
		}
		a := &d.Ledger.Attempts[p.Attempt]
		if landed {
			a.Outcome = p.Outcome
			p.Open.Record(a)
			if p.Carry != nil {
				d.CarryReview(*p.Carry, a.Head, issue.KeyMarker(issue.KindReview, ledger.TimeKey(a.Started)))
			}
		} else {
			diagnostic := p.Error
			if diagnostic == "" {
				diagnostic = "no push error was recorded"
			}
			a.Outcome = ledger.OutcomePushFailed
			a.Detail = fmt.Sprintf("Push of %s to %s (expected lease %q) did not land. %s", a.Head, issue.BranchName(n), p.Expected, diagnostic)
			if a.Class().Is(ledger.KindNit) && p.Carry != nil {
				d.DropNits(p.Carry.PR, p.Carry.Source, a.Detail)
			}
			for i := p.Start; i < p.End; i++ {
				if i != p.Attempt {
					// No other row in this batch records a delivered head.
					d.Ledger.Attempts[i].Head = ""
				}
			}
		}
		d.Push = nil
		d.ShowLedger(n)
	})
}

// deliveryPRBody is the body of kindling's pull request for issue n. The
// trailer and boilerplate refer to the issue without a GitHub closing keyword.
// Kindling closes the issue after filing the drafts. phase.go compares an
// observed body with this text, so both must use it.
func deliveryPRBody(n int, summary string) string {
	return fmt.Sprintf("%s\n\n_Opened by kindling. The ledger of attempts is on the issue. Kindling finishes the issue after the merge, once the issues this change drafts are filed._\n\n%s\n", issue.Neutralise(summary), author.IssueTrailer(n))
}

// ensurePR opens the branch's pull request as a draft, or updates the open one.
// It looks the pull request up by branch first, so a repeat finds it. When
// applying a plan to a kept PR, the checked head and PR number must still
// match. Its title and body are observed again before a future reconcile can
// review or merge the checked head.
func (s *Kindling) ensurePR(ctx context.Context, j *attempt.Job, n int, title, summary string, kept issue.KeptPR) error {
	defer j.ShowStep(updatingGitHub)()
	body := deliveryPRBody(n, summary)
	pr, err := s.gh.PRForBranch(ctx, issue.BranchName(n))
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
		return s.gh.EditPR(ctx, pr.Number, title, body)
	}
	_, err = s.gh.CreatePR(ctx, issue.BranchName(n), s.defaultBranch, title, body, true)
	return err
}

const lastCheckName = "last-check.md"

// WriteLastReport replaces the previous report so triage sees the latest
// check failure, if any.
func (s *Kindling) WriteLastReport(n int, report string) {
	if err := os.WriteFile(filepath.Join(s.ws.IssueDir(n), lastCheckName), []byte(report), 0o644); err != nil {
		s.log.Warn("write last check report", "issue", n, "err", err)
	}
}

// branchIssue is the inverse of branchName.
func branchIssue(branch string) (int, bool) {
	var n int
	if _, err := fmt.Sscanf(branch, "kindling/issue-%d", &n); err != nil || issue.BranchName(n) != branch {
		return 0, false
	}
	return n, true
}

// prIssue identifies Kindling's work branches in the target repository.
func prIssue(pr github.PR, repo string) (int, bool) {
	if !pr.HeadIn(repo) {
		return 0, false
	}
	return branchIssue(pr.Head.Ref)
}

// openPRsByIssue indexes the open delivery pull requests by issue.
func (s *Kindling) openPRsByIssue(ctx context.Context) (map[int]*github.PR, error) {
	prs, err := s.gh.OpenPRs(ctx)
	if err != nil {
		return nil, err
	}
	return openPRByIssue(prs, s.gh.Repo), nil
}

func openPRByIssue(prs []github.PR, repo string) map[int]*github.PR {
	byIssue := map[int]*github.PR{}
	for _, pr := range prs {
		if n, ok := prIssue(pr, repo); ok {
			p := pr
			byIssue[n] = &p
		}
	}
	return byIssue
}

// OutsidePaths fails a change that touches a path outside the patterns of
// role's configuration, with a report naming the paths. It runs where the
// commit is made, before the checks, so the agent cannot skip it.
func (s *Kindling) OutsidePaths(ctx context.Context, work, role string) (string, error) {
	paths, err := s.ws.Outside(ctx, work, s.config().Roles[role].Paths)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return fmt.Sprintf("The %s may change only files matching %s. Your change also touches:\n\n- %s\n\nRevert those paths.",
		role, strings.Join(s.config().Roles[role].Paths, ", "), strings.Join(paths, "\n- ")), nil
}
