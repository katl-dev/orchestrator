package filing

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// Lineage returns the open epics above an issue whose parent is n, nearest
// first, with their open blockers; n is 0 for an issue with no parent. The walk
// follows parent links through every issue, open or closed, epic or not, but
// only an open epic is returned, so only its blockers hold the issue. memo
// holds the issues already read, by number, and gains those this walk reads; a
// nil memo starts empty. The walk stops at an issue it has seen.
func (f *Filer) Lineage(ctx context.Context, n int, memo map[int]issue.Ancestor) ([]issue.Ancestor, error) {
	parents, err := SplitParents(f.store)
	if err != nil {
		return nil, err
	}
	return f.LineageWithSplits(ctx, n, memo, parents)
}

// LineageWithSplits is Lineage with the split ancestry already read, as
// ReadWithSplits returns it.
func (f *Filer) LineageWithSplits(ctx context.Context, n int, memo map[int]issue.Ancestor, splitParents map[int]int) ([]issue.Ancestor, error) {
	if memo == nil {
		memo = map[int]issue.Ancestor{}
	}
	var found []issue.Ancestor
	seen := map[int]bool{}
	next := []int{n}
	for len(next) > 0 {
		n, next = next[0], next[1:]
		if n == 0 || seen[n] {
			continue
		}
		seen[n] = true
		a, ok := memo[n]
		if !ok {
			i, blockers, err := f.gh.IssueGraph(ctx, n)
			if err != nil {
				return nil, err
			}
			a = issue.Ancestor{Issue: i, Blockers: blockers}
			memo[n] = a
		}
		if a.Issue.State == "open" && issue.IsEpic(a.Issue) {
			found = append(found, a)
		}
		if original := splitParents[n]; original != 0 && original != a.Issue.Parent {
			// A conflicting manual parent must not hide either ancestry.
			next = append(next, original)
		}
		next = append(next, a.Issue.Parent)
	}
	return found, nil
}
