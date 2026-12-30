package filing

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// CheckResultDrafts returns what an author must correct before its turn ends: a
// report when the drafts are more than limit, cannot be filed, reuse the key of
// a draft in kept or are too long for the comment that keeps them, and "" when
// they can be filed.
func (f *Filer) CheckResultDrafts(ctx context.Context, n int, role string, drafts []issue.Draft, limit int, kept []issue.Draft) (report string, err error) {
	refused := func(why string) string {
		return fmt.Sprintf("Your result's drafts cannot be filed: %s. Correct the drafts and end your turn with the result again.", why)
	}
	// Deliberate duplication: washupProblems in roles/validate.go also enforces
	// a configured draft cap. Share the check when both paths use the same
	// rules for counting drafts already in force against the cap.
	// A result with no drafts adds nothing, so a set already over the cap does
	// not refuse it.
	if len(drafts) > 0 && len(kept)+len(drafts) > limit {
		if len(kept) > 0 {
			return refused(fmt.Sprintf("%d in force and %d returned make %d drafts; the limit is %d for the whole set", len(kept), len(drafts), len(kept)+len(drafts), limit)), nil
		}
		return refused(fmt.Sprintf("%d drafts; the limit is %d", len(drafts), limit)), nil
	}
	if _, err := f.CheckDrafts(ctx, n, drafts); err != nil {
		var r Refusal
		if errors.As(err, &r) {
			return refused(r.Error()), nil
		}
		return "", err
	}
	if key, ok := reusedKey(drafts, kept); ok {
		return refused(fmt.Sprintf("draft %q reuses the key of a draft in force", key)), nil
	}
	d := issue.AttemptDrafts{Drafts: drafts}
	size := len(issue.RenderDrafts(role, d)) + len(issue.KeyMarker(issue.KindDrafts, ledger.TimeKey(d.Started))) + len("\n\n\n")
	if size > issue.MaxCommentBody {
		return fmt.Sprintf("Your result's drafts are %d characters once recorded, and at most %d fit in the comment that keeps the drafts. Shorten the bodies or workflows, then end your turn with the result again.", size, issue.MaxCommentBody), nil
	}
	return "", nil
}

// reusedKey returns the key of the first draft that has the key of a draft in
// kept.
func reusedKey(drafts, kept []issue.Draft) (string, bool) {
	for _, d := range drafts {
		if slices.ContainsFunc(kept, func(k issue.Draft) bool { return k.Key == d.Key }) {
			return d.Key, true
		}
	}
	return "", false
}
