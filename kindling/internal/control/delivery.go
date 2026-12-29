package control

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// stagedDelivery stages a checked batch, including the author's complete
// decision account, for a leased push of the head its final row names. The
// pass settles that row from the observed branch or PR head, retrying an
// interrupted push if its lease still holds. An unchanged kept PR pushes
// nothing and only needs the durable plan application before its PR edit.
type stagedDelivery struct {
	batch    []Attempt
	final    int    // index of the row that carries the head
	expected string // the branch's commit the push must replace
	drafts   []draft
	carry    *pushReview
	open     *pullRequestText // nil when the delivery opens no pull request
	keptPR   int              // the PR a replacement plan keeps, which must still be open at the head
}

func (t stagedDelivery) apply(n int, d *issueDocument) error {
	a := t.batch[t.final]
	if a.Role == config.RoleDesigner || len(t.drafts) > 0 {
		d.addAttemptDrafts(n, a, t.drafts)
	}
	// Once staged, push recovery owns these records, including on restart.
	for _, rec := range t.batch {
		d.removeRunning(rec.Started)
	}
	start := len(d.Ledger.Attempts)
	d.Ledger.Attempts = append(d.Ledger.Attempts, t.batch...)
	if a.Unchanged {
		t.open.record(&d.Ledger.Attempts[start+t.final])
		d.showLedger(n)
		return nil
	}
	d.Push = &pendingPush{Start: start, End: start + len(t.batch), Attempt: start + t.final, Outcome: a.Outcome, Expected: t.expected, Carry: t.carry, Open: t.open}
	d.Ledger.Attempts[d.Push.Attempt].Outcome = outcomePushing
	return nil
}

// record puts the pull request's text on the delivered row, from which a
// later pass can open or edit the pull request.
func (t *pullRequestText) record(a *Attempt) {
	if t == nil {
		return
	}
	summary := t.Summary
	a.KeptPRTitle, a.KeptPRSummary = t.Title, &summary
}

// pullRequest is what an author's delivery leaves to open or update once its
// head is on the branch.
type pullRequest struct {
	text pullRequestText
	kept keptPR
}

// keptPR identifies a pull request whose text is edited only while it is open
// at the checked head. It is zero otherwise.
type keptPR struct {
	number int
	head   string
}

// pullRequestUpdate is a jobUpdate after which the loop opens or updates the
// issue's pull request.
type pullRequestUpdate interface {
	pullRequest() (pullRequest, bool)
}

func (t stagedDelivery) pullRequest() (pullRequest, bool) {
	if t.open == nil {
		return pullRequest{}, false
	}
	pr := pullRequest{text: *t.open}
	if t.keptPR != 0 {
		pr.kept = keptPR{number: t.keptPR, head: t.batch[t.final].Head}
	}
	return pr, true
}

// pushPending makes the leased push that issue n's document has staged and
// settles it as landed. It does nothing without a staged push, or with one
// that has a saved error. It saves a push error only while ctx is live: a
// cancelled or timed-out push leaves no error, so a later pass may repeat it. A
// saved error means Git or GitHub answered, and the next pass settles from a
// fresh observation instead of repeating. The push is made from the mirror,
// which holds the commits of every worktree and outlives them.
func (s *Kindling) pushPending(ctx context.Context, j *job, n int) error {
	doc, err := s.store.load(n)
	if err != nil {
		return err
	}
	head, pending := doc.pendingHead()
	if !pending || doc.Push.Error != "" {
		return nil
	}
	restore := j.showStep("pushing")
	err = s.ws.Push(ctx, s.ws.Mirror(), branchName(n), doc.Push.Expected, head)
	restore()
	if err != nil {
		if ctx.Err() == nil {
			// Repeating this write only overwrites the pending push's error field.
			if storeErr := s.store.edit(n, func(d *issueDocument) {
				if d.Push != nil {
					d.Push.Error = truncateBytes(err.Error(), 2000)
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
		doc, err := s.store.load(n)
		if err != nil {
			return err
		}
		if head, pending := doc.pendingHead(); pending {
			// A rebase or an amendment can land while the ref holds a stopped
			// author's unfinished work, which only its own commit may clear.
			if err := s.ws.DropCommit(ctx, n, head); err != nil {
				return fmt.Errorf("drop delivered work: %w", err)
			}
		}
	}
	return s.store.edit(n, func(d *issueDocument) {
		p := d.Push
		if p == nil {
			return
		}
		a := &d.Ledger.Attempts[p.Attempt]
		if landed {
			a.Outcome = p.Outcome
			p.Open.record(a)
			if p.Carry != nil {
				d.carryReview(*p.Carry, a.Head, keyMarker(kindReview, timeKey(a.Started)))
			}
		} else {
			diagnostic := p.Error
			if diagnostic == "" {
				diagnostic = "no push error was recorded"
			}
			a.Outcome = outcomePushFailed
			a.Detail = fmt.Sprintf("Push of %s to %s (expected lease %q) did not land. %s", a.Head, branchName(n), p.Expected, diagnostic)
			if a.class().is(kindNit) && p.Carry != nil {
				d.dropNits(p.Carry.PR, p.Carry.Source, a.Detail)
			}
			for i := p.Start; i < p.End; i++ {
				if i != p.Attempt {
					// No other row in this batch records a delivered head.
					d.Ledger.Attempts[i].Head = ""
				}
			}
		}
		d.Push = nil
		d.showLedger(n)
	})
}

// deliveryPRBody is the body of kindling's pull request for issue n. The
// trailer and boilerplate refer to the issue without a GitHub closing keyword.
// Kindling closes the issue after filing the drafts. phase.go compares an
// observed body with this text, so both must use it.
func deliveryPRBody(n int, summary string) string {
	return fmt.Sprintf("%s\n\n_Opened by kindling. The ledger of attempts is on the issue. Kindling finishes the issue after the merge, once the issues this change drafts are filed._\n\n%s\n", neutralise(summary), issueTrailer(n))
}

// ensurePR opens the branch's pull request as a draft, or updates the open one.
// It looks the pull request up by branch first, so a repeat finds it. When
// applying a plan to a kept PR, the checked head and PR number must still
// match. Its title and body are observed again before a future reconcile can
// review or merge the checked head.
func (s *Kindling) ensurePR(ctx context.Context, j *job, n int, title, summary string, kept keptPR) error {
	defer j.showStep(updatingGitHub)()
	body := deliveryPRBody(n, summary)
	pr, err := s.gh.PRForBranch(ctx, branchName(n))
	if err != nil {
		return err
	}
	if kept.number != 0 {
		if pr == nil || pr.State != "open" || pr.Number != kept.number || pr.Head.SHA != kept.head {
			return fmt.Errorf("PR #%d is not open at the checked replacement head %s", kept.number, shortSHA(kept.head))
		}
		if pr.Title == title && strings.TrimSpace(pr.Body) == strings.TrimSpace(body) {
			return nil
		}
	}
	if pr != nil && pr.State == "open" {
		return s.gh.EditPR(ctx, pr.Number, title, body)
	}
	_, err = s.gh.CreatePR(ctx, branchName(n), s.defaultBranch, title, body, true)
	return err
}

const lastCheckName = "last-check.md"

// writeLastReport replaces the previous report so triage sees the latest
// check failure, if any.
func (s *Kindling) writeLastReport(n int, report string) {
	if err := os.WriteFile(filepath.Join(s.ws.IssueDir(n), lastCheckName), []byte(report), 0o644); err != nil {
		s.log.Warn("write last check report", "issue", n, "err", err)
	}
}

func branchName(n int) string { return fmt.Sprintf("kindling/issue-%d", n) }

// branchIssue is the inverse of branchName.
func branchIssue(branch string) (int, bool) {
	var n int
	if _, err := fmt.Sscanf(branch, "kindling/issue-%d", &n); err != nil || branchName(n) != branch {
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

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > 4000 {
		out = "…" + out[len(out)-4000:]
	}
	return out
}

// outsidePaths fails a change that touches a path outside the patterns of
// role's configuration, with a report naming the paths. It runs where the
// commit is made, before the checks, so the agent cannot skip it.
func (s *Kindling) outsidePaths(ctx context.Context, work, role string) (string, error) {
	paths, err := s.ws.Outside(ctx, work, s.config().Roles[role].Paths)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return fmt.Sprintf("The %s may change only files matching %s. Your change also touches:\n\n- %s\n\nRevert those paths.",
		role, strings.Join(s.config().Roles[role].Paths, ", "), strings.Join(paths, "\n- ")), nil
}
