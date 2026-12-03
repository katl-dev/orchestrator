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
// and the seed's own findings. Shared instructions come from the role file, so
// the brief is the only part that differs between attempts of a role.

func (s *Seed) issueText(ctx context.Context, o observed) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "# Issue #%d: %s\n\n%s\n", o.issue.Number, o.issue.Title, strings.TrimSpace(o.issue.Body))
	comments, err := s.gh.Comments(ctx, o.issue.Number)
	if err != nil {
		return "", err
	}
	header := false
	for _, c := range comments {
		if !slices.Contains(s.authors, c.User.Login) || strings.Contains(c.Body, "<!-- seed:") {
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

func (s *Seed) implementBrief(ctx context.Context, o observed, fix *fixInput) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(text)
	if fix == nil {
		b.WriteString("\n# Task\n\nImplement this issue in /work, which is a clean checkout of the default branch.\n")
	} else {
		fmt.Fprintf(&b, "\n# Task\n\n/work holds the head of pull request #%d for this issue. Fix what is reported below and nothing else.\n", o.pr.Number)
		if len(fix.ci) > 0 {
			b.WriteString("\n## CI failures\n")
			for _, job := range fix.ci {
				fmt.Fprintf(&b, "\n### %s: %s\n\n%s\n", job.Name, job.Conclusion, s.ciExcerpt(ctx, job.ID))
			}
		}
		if fix.review != nil {
			fmt.Fprintf(&b, "\n## Review findings\n\n%s\n", fix.review.Summary)
			for _, f := range fix.review.Findings {
				fmt.Fprintf(&b, "\n- %s `%s:%d`: %s", f.Severity, f.Path, f.Line, f.Body)
			}
			b.WriteString("\n")
		}
	}
	if handback, err := os.ReadFile(filepath.Join(s.ws.issueDir(o.issue.Number), "handback.md")); err == nil {
		if li := o.ledger.lastImplementer(); li != nil && li.Outcome != outcomeDone {
			fmt.Fprintf(&b, "\n## Hand-back from the previous attempt\n\n%s\n", handback)
		}
	}
	return b.String(), nil
}

// ciExcerpt returns the end of a failed Actions job's log.
func (s *Seed) ciExcerpt(ctx context.Context, id int64) string {
	log, err := s.gh.JobLog(ctx, id)
	if err != nil {
		s.log.Warn("read job log", "job", id, "err", err)
		return "(the job's log could not be read)"
	}
	return "```\n" + lastLines(log, 60) + "\n```"
}

func (s *Seed) reviewBrief(ctx context.Context, o observed) (string, error) {
	text, err := s.issueText(ctx, o)
	if err != nil {
		return "", err
	}
	return text + fmt.Sprintf(`
# Task

Review pull request #%d, which implements this issue. /work holds its head
(%s), read-only. The change against the default branch is in
/launch/diff.patch.
`, o.pr.Number, o.pr.Head.SHA), nil
}
