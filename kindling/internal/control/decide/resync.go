package decide

import (
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// IdleUntilUnblocked reports whether an issue cannot move until a blocker
// closes, which the issue list already says, so reconciling it would read
// GitHub only to wait again. An issue with a pull request is always
// reconciled so it can take steps that do not need agent admission.
// A held issue is reconciled too, so that its hold is recorded.
// inherited says an open epic above the issue has a blocker that holds it,
// which its own count does not show. A parent (an epic with a sub-issue) is
// always reconciled, because its status and its closing are derived from its
// sub-issues and not from its blockers; any other issue with sub-issues idles
// on its blockers like one without. A split
// marker schedules recovery until the ledger records completion or refusal.
func IdleUntilUnblocked(i github.Issue, hasPR, inherited bool) bool {
	blocked := i.Dependencies.BlockedBy > 0 || inherited
	return blocked && !strings.Contains(i.Body, issue.MarkerPrefix(issue.KindSplit)) && !strings.Contains(i.Body, issue.MarkerPrefix(issue.KindClosingPending)) && !issue.IsParent(i) && !hasPR && !i.HasLabel(issue.LabelActionNeeded)
}

// CapCandidate reports whether an issue may hold a place under the cap on open
// pull requests, and on which pull request, zero for delivery still to finish.
// read says doc was loaded, without which only an open pull request counts.
func CapCandidate(i github.Issue, pr *github.PR, doc issue.Document, read bool, authorRole string) (int, bool) {
	if issue.Held(i, pr) || doc.Ledger.Raised() {
		return 0, false
	}
	if pr != nil {
		return pr.Number, true
	}
	last := doc.Ledger.LastAuthor(authorRole)
	delivering := ContinuesImplementation(doc.Suspended) || doc.Push != nil || (last != nil && last.Outcome == ledger.OutcomeDone && last.Head != "")
	return 0, read && delivering
}
