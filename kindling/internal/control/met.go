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
)

// Commit abbreviations may come from SHA-1 or SHA-256 repositories.
var metCommit = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

func (a Attempt) closedMet() bool {
	return a.Outcome == outcomeMet && a.Met != nil && a.Met.Closed
}

func (s *Kindling) checkMet(ctx context.Context, work string, claim metClaim, rec *Attempt) error {
	rec.Met = &MetEvidence{Account: claim.Account, Refs: claim.Refs}
	rec.Detail = oneLine(claim.Account, 300)
	rec.Outcome = outcomeMetUnchecked

	switch {
	case strings.TrimSpace(claim.Account) == "" || utf8.RuneCountInString(claim.Account) > 4000:
		rec.Met.Unchecked = "the account must contain 1 to 4,000 characters"
	case len(claim.Refs) == 0 || len(claim.Refs) > 10:
		rec.Met.Unchecked = "the claim must give 1 to 10 references"
	default:
		base := "origin/" + s.defaultBranch
		for _, ref := range claim.Refs {
			if err := ctx.Err(); err != nil {
				return err
			}
			switch {
			case metCommit.MatchString(ref):
				if _, err := s.ws.git(ctx, work, nil, "merge-base", "--is-ancestor", ref, base); err != nil {
					rec.Met.Unchecked = fmt.Sprintf("could not verify commit %q on the default branch", ref)
				}
			case !filepath.IsLocal(ref) || strings.HasPrefix(ref, "-") ||
				strings.ContainsAny(ref, ":\x00") || strings.ContainsFunc(ref, unicode.IsSpace) ||
				slices.Contains(strings.Split(ref, "/"), ".."):
				rec.Met.Unchecked = fmt.Sprintf("invalid reference %q", ref)
			default:
				if _, err := s.ws.git(ctx, work, nil, "cat-file", "-e", base+":"+ref); err != nil {
					rec.Met.Unchecked = fmt.Sprintf("could not verify path %q in the default branch tree", ref)
				}
			}
			if rec.Met.Unchecked != "" {
				break
			}
		}
	}
	if rec.Met.Unchecked == "" {
		rec.Outcome = outcomeMet
	}
	return ctx.Err()
}

func (s *Kindling) closeMet(ctx context.Context, o observed) error {
	n := o.issue.Number
	a := o.ledger.last()
	var b strings.Builder
	fmt.Fprintf(&b, "The %s found that the default branch already meets this issue's Done-when, so kindling closes it with no change.\n\n%s\n\nMet by:\n",
		a.Role, neutralise(a.Met.Account))
	for _, ref := range a.Met.Refs {
		if ticks := strings.Count(ref, "`"); ticks > 0 {
			fence := strings.Repeat("`", ticks+1)
			fmt.Fprintf(&b, "- %s %s %s\n", fence, ref, fence)
		} else {
			fmt.Fprintf(&b, "- `%s`\n", ref)
		}
	}

	// The closing marker identifies the same comment on retry. Closing an
	// already closed issue changes nothing, and a closed issue derives actNone.
	if err := s.publishClosing(ctx, n, b.String(), nil); err != nil {
		return err
	}
	if err := s.gh.CloseIssue(ctx, n); err != nil {
		return err
	}
	return s.recordDisplay(ctx, n, func(d *issueDocument) {
		for i := range d.Ledger.Attempts {
			attempt := &d.Ledger.Attempts[i]
			if attempt.Outcome == outcomeMet && attempt.Met != nil && attempt.Started.Equal(a.Started) {
				attempt.Met.Closed = true
				break
			}
		}
	})
}
