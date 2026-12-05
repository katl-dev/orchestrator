package control

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Briefs carry only text written by allowed authors: the issue, their comments
// and kindling's own findings. Shared instructions come from the role file, so
// the brief is the only part that differs between attempts of a role.

func (s *Kindling) issueText(ctx context.Context, o observed) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "# Issue #%d: %s\n\n%s\n", o.issue.Number, o.issue.Title, stripMarkers(o.issue.Body))
	comments, err := s.gh.Comments(ctx, o.issue.Number)
	if err != nil {
		return "", err
	}
	header := false
	for _, c := range comments {
		if !s.admitted(c) {
			continue
		}
		if !header {
			b.WriteString("\n## Comments\n")
			header = true
		}
		fmt.Fprintf(&b, "\n**%s** wrote:\n\n%s\n", c.User.Login, strings.TrimSpace(c.Body))
	}
	return b.String(), nil
}

// trusts reports whether text by login may reach a model.
func (s *Kindling) trusts(login string) bool { return slices.Contains(s.authors, login) }

// render is what a model may read of text by login: an admitted author's text
// without kindling's markers, which carry state for kindling and mean nothing
// to a model. A marker is stripped only after admission, so an outsider cannot
// pass text off as kindling's.
func (s *Kindling) render(login, text string) (string, bool) {
	if !s.trusts(login) {
		return "", false
	}
	return stripMarkers(text), true
}

// admitted reports whether a comment is text a person with a say wrote, not one
// of kindling's own.
func (s *Kindling) admitted(c github.Comment) bool {
	return s.trusts(c.User.Login) && !strings.Contains(c.Body, "<!-- kindling:")
}

// writePRComments adds what admitted authors said on the pull request, which
// is where the maintainer asks for changes to a PR that is theirs to merge.
func (s *Kindling) writePRComments(b *strings.Builder, comments []github.Comment) {
	header := false
	for _, c := range comments {
		if !s.admitted(c) {
			continue
		}
		if !header {
			b.WriteString("\n## Comments on the pull request\n")
			header = true
		}
		fmt.Fprintf(b, "\n**%s** wrote:\n\n%s\n", c.User.Login, strings.TrimSpace(c.Body))
	}
}

func (s *Kindling) implementBrief(ctx context.Context, o observed, fix *fixInput) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	if fix != nil {
		comments, err := s.gh.Comments(ctx, o.pr.Number)
		if err != nil {
			return "", err
		}
		s.writePRComments(&b, comments)
	}
	if fix == nil {
		b.WriteString("\n# Task\n\nImplement this issue in /work, which is a clean checkout of the default branch.\n")
	} else {
		fmt.Fprintf(&b, "\n# Task\n\n/work holds the head of pull request #%d for this issue. Fix what is reported below and nothing else. Your summary and commit message replace the earlier ones, so they still describe the pull request's whole change, not only this fix.\n", o.pr.Number)
		if o.ledger.rebasedTo(fix.head) {
			b.WriteString("\nThis head is the pull request rebased onto the default branch, so a failure may come from how the change combines with work merged since it was written. Keep that work intact.\n")
		}
		if fix.asked {
			b.WriteString("\nThe maintainer read the pull request and asked for changes in a comment on the pull request, above. Make them.\n")
		}
		if len(fix.ci) > 0 {
			b.WriteString("\n## CI failures\n")
			for _, job := range fix.ci {
				fmt.Fprintf(&b, "\n### %s: %s\n\n%s\n", job.Name, job.Conclusion, s.ciExcerpt(ctx, job.ID))
			}
		}
		if fix.review != nil {
			b.WriteString("\n## Review findings\n")
			writeReview(&b, fix.review)
		}
	}
	writeAgreedPlan(&b, o.plan)
	if handback, err := os.ReadFile(filepath.Join(s.ws.issueDir(o.issue.Number), "handback.md")); err == nil {
		if li := o.ledger.lastAuthor(o.authorRole()); li != nil && li.Outcome != outcomeDone {
			fmt.Fprintf(&b, "\n## Hand-back from the previous attempt\n\n%s\n", handback)
		}
	}
	return b.String(), nil
}

func (s *Kindling) conflictBrief(ctx context.Context, o observed, conflicted []string) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, `
# Task

Pull request #%d implements this issue, and the default branch has since
changed so that the pull request no longer applies. /work holds the default
branch with the pull request's whole change applied on top, uncommitted.
/launch/pr.patch is the pull request's change as it was written.

Resolve the conflicts so that the result keeps everything the default branch
changed and still does what the pull request intended.
`, o.pr.Number)
	if len(conflicted) > 0 {
		b.WriteString("\nThese files hold conflict markers:\n\n")
		for _, f := range conflicted {
			fmt.Fprintf(&b, "- %s\n", f)
		}
	}
	return b.String(), nil
}

// ciExcerpt returns the end of a failed Actions job's log.
func (s *Kindling) ciExcerpt(ctx context.Context, id int64) string {
	log, err := s.gh.JobLog(ctx, id)
	if err != nil {
		s.log.Warn("read job log", "job", id, "err", err)
		return "(the job's log could not be read)"
	}
	return "```\n" + lastLines(log, 60) + "\n```"
}

// reviewBrief briefs a review of the PR head. A later round carries the
// earlier review, so the reviewer checks its findings instead of starting
// over; haveChanges says /launch/changes.patch holds the diff since then.
func (s *Kindling) reviewBrief(ctx context.Context, o observed, haveChanges bool) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, `
# Task

Review pull request #%d, which implements this issue. /work holds its head
(%s), read-only, and it has passed the repository's checks. The change against
the default branch is in /launch/diff.patch.
`, o.pr.Number, o.pr.Head.SHA)
	writeAgreedPlan(&b, o.plan)
	if o.review == nil {
		b.WriteString("\nThis is the first review of the pull request: report every blocking finding.\n")
		return b.String(), nil
	}
	fmt.Fprintf(&b, "\n## Earlier review\n\nThe review of %s asked for the changes below. This is a later round.\n", shortSHA(o.review.Head))
	if haveChanges {
		b.WriteString("What changed since then is in /launch/changes.patch.\n")
	}
	writeReview(&b, o.review)
	writeEarlierRounds(&b, o.reviews)
	return b.String(), nil
}

// writeEarlierRounds lists the reviews before the latest one, one line each, so
// a reader sees how the review moved without the full text of each.
func writeEarlierRounds(b *strings.Builder, reviews []Review) {
	if len(reviews) < 2 {
		return
	}
	b.WriteString("\n## Earlier rounds, oldest first\n\n")
	for _, r := range reviews[:len(reviews)-1] {
		blocking := 0
		for _, f := range r.Findings {
			if f.Severity == "blocking" {
				blocking++
			}
		}
		fmt.Fprintf(b, "- %s, `%s`: %s, %d blocking. %s\n", shortSHA(r.Head), r.Profile, r.Verdict, blocking, oneLine(r.Summary, 300))
	}
}

func writeReview(b *strings.Builder, r *Review) {
	fmt.Fprintf(b, "\n%s\n", r.Summary)
	for _, f := range r.Findings {
		fmt.Fprintf(b, "\n- %s", f.Severity)
		if f.Path != "" {
			fmt.Fprintf(b, " `%s:%d`", f.Path, f.Line)
		}
		fmt.Fprintf(b, ": %s", f.Body)
	}
	b.WriteString("\n")
}

// writeAgreedPlan adds the plan the change is held to, once its reviewer has
// accepted it.
func writeAgreedPlan(b *strings.Builder, p *Plan) {
	if p.agreed() {
		fmt.Fprintf(b, "\n## Agreed plan\n\nAn architect wrote this plan and a reviewer accepted it.\n\n%s\n", strings.TrimSpace(p.Text))
	}
}

// designBrief asks the architect to plan the fix of a rejected head. A revision
// carries the earlier plan and its review.
func (s *Kindling) designBrief(ctx context.Context, o observed) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	rejections := len(o.ledger.rejectionsSinceDesign())
	fmt.Fprintf(&b, "\n# Task\n\nPull request #%d implements this issue. /work holds its head (%s), read-only, and /launch/diff.patch its change against the default branch. %d reviews in a row have rejected it. Plan how to fix it.\n", o.pr.Number, o.pr.Head.SHA, rejections)
	if o.review != nil {
		fmt.Fprintf(&b, "\n## Latest review, of %s: %s\n", shortSHA(o.review.Head), o.review.Verdict)
		writeReview(&b, o.review)
	}
	writeEarlierRounds(&b, o.reviews)
	if o.plan != nil && o.plan.Review != nil && !o.plan.agreed() {
		fmt.Fprintf(&b, "\n## Your earlier plan\n\nThe reviewer did not accept it. Revise it to settle the review below.\n\n%s\n\n## Review of the earlier plan\n", strings.TrimSpace(o.plan.Text))
		writeReview(&b, o.plan.Review)
	}
	return b.String(), nil
}

func (s *Kindling) planReviewBrief(ctx context.Context, o observed) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	fmt.Fprintf(&b, "\n# Task\n\nReview an architect's plan, not a change. Pull request #%d implements this issue; /work holds its head (%s), read-only, and /launch/diff.patch its change. Review rounds on it did not converge, so the architect planned the fix below. Judge whether an implementer following the plan would settle the review's blocking findings and resolve the issue within the repository's rules.\n", o.pr.Number, o.pr.Head.SHA)
	if o.review != nil {
		fmt.Fprintf(&b, "\n## Latest review, of %s\n", shortSHA(o.review.Head))
		writeReview(&b, o.review)
	}
	fmt.Fprintf(&b, "\n## The plan\n\n%s\n", strings.TrimSpace(o.plan.Text))
	return b.String(), nil
}

// rebaseFixBrief asks the fixer to make a rebased PR pass the checks again.
func (s *Kindling) rebaseFixBrief(ctx context.Context, o observed, clean bool, report string) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	how := "Its conflicts were resolved mechanically."
	if clean {
		how = "It applied without conflicts."
	}
	return text + fmt.Sprintf(`
# Task

Kindling rebased pull request #%d, which implements this issue, onto the
default branch. %s /work holds the result, and it fails the checks:

%s

Make the smallest change that makes the checks pass while keeping both what
the default branch changed and what the pull request does.
`, o.pr.Number, how, report), nil
}

func (s *Kindling) recheckBrief(ctx context.Context, o observed) (string, error) {
	text, err := s.issueText(ctx, o)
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
`, o.pr.Number, shortSHA(o.review.Head), shortSHA(o.pr.Head.SHA), shortSHA(o.review.Head), o.review.Verdict)
	writeReview(&b, o.review)
	return b.String(), nil
}

// checkFixBrief asks the fixer to make a change that fails the checks pass
// them, without changing what it says.
func (s *Kindling) checkFixBrief(ctx context.Context, o observed, failure string) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	return text + fmt.Sprintf(`
# Task

/work holds the change that resolves this issue, and it fails the checks:

%s

Make the smallest change that makes the checks pass, such as repairing a
broken link or a malformed table. Keep what the change decides and says.
`, failure), nil
}
