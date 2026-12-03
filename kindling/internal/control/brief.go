package control

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Briefs carry only text written by allowed authors: the issue, their comments
// and kindling's own findings. Shared instructions come from the role file, so
// the brief is the only part that differs between attempts of a role.

func (s *Kindling) issueText(ctx context.Context, o observed) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "# Issue #%d: %s\n\n%s\n", o.issue.Number, o.issue.Title, strings.TrimSpace(o.issue.Body))
	comments, err := s.gh.Comments(ctx, o.issue.Number)
	if err != nil {
		return "", err
	}
	header := false
	for _, c := range comments {
		if !slices.Contains(s.authors, c.User.Login) || strings.Contains(c.Body, "<!-- kindling:") {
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

func (s *Kindling) implementBrief(ctx context.Context, o observed, fix *fixInput) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	if fix == nil {
		b.WriteString("\n# Task\n\nImplement this issue in /work, which is a clean checkout of the default branch.\n")
	} else {
		fmt.Fprintf(&b, "\n# Task\n\n/work holds the head of pull request #%d for this issue. Fix what is reported below and nothing else. Your summary and commit message replace the earlier ones, so they still describe the pull request's whole change, not only this fix.\n", o.pr.Number)
		if o.ledger.rebasedTo(fix.head) {
			b.WriteString("\nThis head is the pull request rebased onto the default branch, so a failure may come from how the change combines with work merged since it was written. Keep that work intact.\n")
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
	if handback, err := os.ReadFile(filepath.Join(s.ws.issueDir(o.issue.Number), "handback.md")); err == nil {
		if li := o.ledger.lastImplementer(); li != nil && li.Outcome != outcomeDone {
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
changed and still does what the pull request intended, then make the checks
pass. Your commit message describes the whole change, not the resolution.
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
	if o.review == nil {
		b.WriteString("\nThis is the first review of the pull request: report every blocking finding.\n")
		return b.String(), nil
	}
	fmt.Fprintf(&b, "\n## Earlier review\n\nThe review of %s asked for the changes below. This is a later round.\n", shortSHA(o.review.Head))
	if haveChanges {
		b.WriteString("What changed since then is in /launch/changes.patch.\n")
	}
	writeReview(&b, o.review)
	return b.String(), nil
}

func writeReview(b *strings.Builder, r *Review) {
	fmt.Fprintf(b, "\n%s\n", r.Summary)
	for _, f := range r.Findings {
		fmt.Fprintf(b, "\n- %s `%s:%d`: %s", f.Severity, f.Path, f.Line, f.Body)
	}
	b.WriteString("\n")
}
