package filing

import (
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Duplicate prefers an open strong match. A closed issue cannot stand
// for new work, but its resemblance can be reported when no open issue matches.
func Duplicate(text issues.Text, corpus map[int]github.Issue, near func(int) bool) (github.Issue, bool) {
	open, recent := map[int]issues.Text{}, map[int]issues.Text{}
	for n, i := range corpus {
		if i.State == "open" {
			open[n] = Text(i)
		} else {
			recent[n] = Text(i)
		}
	}
	if m, ok := issues.Duplicate(text, open, near); ok {
		return corpus[m.Number], true
	}
	if m, ok := issues.Duplicate(text, recent, near); ok {
		return corpus[m.Number], true
	}
	return github.Issue{}, false
}

// Comparable reports whether issue i may be compared with draft d: an admitted
// author's, open or recently closed, of the same epic-ness, and none of the
// source, home, the draft's parent and the issues it names in blocked_by or blocks.
func (f *Filer) Comparable(i github.Issue, d issue.Draft, source, home, parent int, now time.Time) bool {
	switch {
	case i.PullRequest != nil, i.Number == source, i.Number == home, i.Number == parent:
		return false
	case slices.Contains(d.BlockedBy, i.Number), slices.Contains(d.Blocks, i.Number):
		return false
	case !f.trusts(i.User.Login):
		return false
	case i.State != "open" && (i.ClosedAt == nil || now.Sub(*i.ClosedAt) > recentlyClosed):
		return false
	}
	return issue.IsEpic(i) == (d.Kind == issue.DraftEpic)
}

// ownedByBatch reports whether i was filed for a draft of this batch. Leaving
// those out gives a repeated pass the corpus each draft had the first time,
// and keeps the drafts of a batch from being compared with one another.
func (f *Filer) ownedByBatch(i github.Issue, source int, batch map[string]bool) bool {
	o, err := issue.OriginOf(i, f.trusts)
	return err == nil && o != nil && o.For == source && batch[o.DraftKey()]
}

func Text(i github.Issue) issues.Text {
	return issues.Text{Title: i.Title, Body: issue.StripMarkers(i.Body)}
}

// recentlyClosed is how long a closed issue still counts as a duplicate of a
// draft: an older fix would otherwise stop its own regression from being
// filed.
const recentlyClosed = 30 * 24 * time.Hour
