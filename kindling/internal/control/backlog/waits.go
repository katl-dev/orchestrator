package backlog

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Inherit returns an issue's own blockers followed by those of its ancestors
// that it lacks, and whether there were any of the latter. own is not modified.
func Inherit(own []github.Issue, ancestors []issue.Ancestor) (blockers []github.Issue, inherited bool) {
	blockers = slices.Clone(own)
	for _, a := range ancestors {
		for _, b := range a.Blockers {
			if !slices.ContainsFunc(blockers, func(o github.Issue) bool { return o.ID == b.ID }) {
				blockers = append(blockers, b)
				inherited = true
			}
		}
	}
	return blockers, inherited
}

// LocalBlockers returns the numbers of the blockers that are open issues among
// known, which is keyed by number.
func LocalBlockers(blockers []github.Issue, known map[int]issue.Ancestor) []int {
	var numbers []int
	for _, b := range blockers {
		// An external blocker can share a number with a local issue.
		if local, ok := known[b.Number]; ok && local.Issue.ID == b.ID && local.Issue.State == "open" {
			numbers = append(numbers, b.Number)
		}
	}
	return numbers
}

// WithSubIssueEdges adds to blockedBy, for each issue whose parent is one (as
// parent reports), that the parent waits on it. What waits on a parent then
// counts as waiting on its open sub-issues, so they rank by it. An issue that
// is not a parent does not wait on its sub-issues. blockedBy is not modified.
func WithSubIssueEdges(blockedBy map[int][]int, issues []github.Issue, parent func(n int) bool) map[int][]int {
	edges := maps.Clone(blockedBy)
	for _, i := range issues {
		if i.Parent != 0 && parent(i.Parent) {
			edges[i.Parent] = append(slices.Clone(edges[i.Parent]), i.Number)
		}
	}
	return edges
}

// BlockedReason says what an issue waits on: its blockers, and for a blocker
// that is a parent, the open sub-issues that kindling will never work.
func BlockedReason(i github.Issue, blockers []github.Issue, unworked map[int][]github.Issue, reasons map[int64]string) string {
	if len(blockers) == 0 {
		return fmt.Sprintf("blocked by %d open issues", i.Dependencies.BlockedBy)
	}
	names := make([]string, len(blockers))
	for k, b := range blockers {
		names[k] = fmt.Sprintf("#%d (%s)", b.Number, b.Title)
		if reason := reasons[b.ID]; reason != "" {
			names[k] += ", not worked: " + reason
		}
		if subs := unworked[b.Number]; len(subs) > 0 {
			held := make([]string, len(subs))
			for j, sub := range subs {
				held[j] = fmt.Sprintf("#%d (%s)", sub.Number, sub.Title)
			}
			names[k] += ", which waits on " + strings.Join(held, ", ") + ", not worked by kindling"
		}
	}
	return "blocked by " + strings.Join(names, ", ")
}
