package control

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// Commit abbreviations may come from SHA-1 or SHA-256 repositories.
var metCommit = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// metChecker decides whether a claim that the default branch already meets an
// issue holds up, for every job that can make one.
type metChecker struct {
	base func() string
	git  interface {
		Contains(ctx context.Context, dir, descendant, ancestor string) (bool, error)
		Git(ctx context.Context, dir string, stdin []byte, args ...string) (string, error)
	}
}

func (c *metChecker) check(ctx context.Context, work string, claim metClaim, rec *issue.Attempt) error {
	rec.Met = &issue.MetEvidence{Account: claim.Account, Refs: claim.Refs}
	rec.Detail = issue.OneLine(claim.Account, 300)
	rec.Outcome = issue.OutcomeMetUnchecked

	switch {
	case strings.TrimSpace(claim.Account) == "" || utf8.RuneCountInString(claim.Account) > 4000:
		rec.Met.Unchecked = "the account must contain 1 to 4,000 characters"
	case len(claim.Refs) == 0 || len(claim.Refs) > 10:
		rec.Met.Unchecked = "the claim must give 1 to 10 references"
	default:
		base := c.base()
		for _, ref := range claim.Refs {
			if err := ctx.Err(); err != nil {
				return err
			}
			switch {
			case metCommit.MatchString(ref):
				if ok, err := c.git.Contains(ctx, work, base, ref); err != nil || !ok {
					rec.Met.Unchecked = fmt.Sprintf("could not verify commit %q on the default branch", ref)
				}
			case !filepath.IsLocal(ref) || strings.HasPrefix(ref, "-") ||
				strings.ContainsAny(ref, ":\x00") || strings.ContainsFunc(ref, unicode.IsSpace) ||
				slices.Contains(strings.Split(ref, "/"), ".."):
				rec.Met.Unchecked = fmt.Sprintf("invalid reference %q", ref)
			default:
				if _, err := c.git.Git(ctx, work, nil, "cat-file", "-e", base+":"+ref); err != nil {
					rec.Met.Unchecked = fmt.Sprintf("could not verify path %q in the default branch tree", ref)
				}
			}
			if rec.Met.Unchecked != "" {
				break
			}
		}
	}
	if rec.Met.Unchecked == "" {
		rec.Outcome = issue.OutcomeMet
	}
	return ctx.Err()
}

func metClosingBody(a *issue.Attempt) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The %s found that the default branch already meets this issue's Done-when, so kindling closes it with no change.\n\n%s\n\nMet by:\n",
		a.Role, issue.Neutralise(a.Met.Account))
	for _, ref := range a.Met.Refs {
		if ticks := strings.Count(ref, "`"); ticks > 0 {
			fence := strings.Repeat("`", ticks+1)
			fmt.Fprintf(&b, "- %s %s %s\n", fence, ref, fence)
		} else {
			fmt.Fprintf(&b, "- `%s`\n", ref)
		}
	}
	return b.String()
}

func (s *Kindling) closeMet(ctx context.Context, o observed) error {
	n := o.issue.Number
	a := o.ledger.Last()
	if err := s.publishClosing(ctx, n, metClosingBody(a), nil, &issue.Completion{Decision: a.Started}); err != nil {
		return err
	}
	return s.closeCompletedIssue(ctx, n)
}
