package author

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Commit abbreviations may come from SHA-1 or SHA-256 repositories.
var metCommit = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// MetChecker decides whether a claim that the default branch already meets an
// issue holds up, for every job that can make one.
type MetChecker struct {
	Base func() string
	Git  interface {
		Contains(ctx context.Context, dir, descendant, ancestor string) (bool, error)
		Git(ctx context.Context, dir string, stdin []byte, args ...string) (string, error)
	}
}

func (c *MetChecker) Check(ctx context.Context, work string, claim MetClaim, rec *ledger.Attempt) error {
	rec.Met = &ledger.MetEvidence{Account: claim.Account, Refs: claim.Refs}
	rec.Detail = ledger.OneLine(claim.Account, 300)
	rec.Outcome = ledger.OutcomeMetUnchecked

	switch {
	case strings.TrimSpace(claim.Account) == "" || utf8.RuneCountInString(claim.Account) > 4000:
		rec.Met.Unchecked = "the account must contain 1 to 4,000 characters"
	case len(claim.Refs) == 0 || len(claim.Refs) > 10:
		rec.Met.Unchecked = "the claim must give 1 to 10 references"
	default:
		base := c.Base()
		for _, ref := range claim.Refs {
			if err := ctx.Err(); err != nil {
				return err
			}
			switch {
			case metCommit.MatchString(ref):
				if ok, err := c.Git.Contains(ctx, work, base, ref); err != nil || !ok {
					rec.Met.Unchecked = fmt.Sprintf("could not verify commit %q on the default branch", ref)
				}
			case !filepath.IsLocal(ref) || strings.HasPrefix(ref, "-") ||
				strings.ContainsAny(ref, ":\x00") || strings.ContainsFunc(ref, unicode.IsSpace) ||
				slices.Contains(strings.Split(ref, "/"), ".."):
				rec.Met.Unchecked = fmt.Sprintf("invalid reference %q", ref)
			default:
				if _, err := c.Git.Git(ctx, work, nil, "cat-file", "-e", base+":"+ref); err != nil {
					rec.Met.Unchecked = fmt.Sprintf("could not verify path %q in the default branch tree", ref)
				}
			}
			if rec.Met.Unchecked != "" {
				break
			}
		}
	}
	if rec.Met.Unchecked == "" {
		rec.Outcome = ledger.OutcomeMet
	}
	return ctx.Err()
}
