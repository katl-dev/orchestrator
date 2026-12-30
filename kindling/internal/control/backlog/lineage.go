package backlog

import (
	"context"
	"log/slog"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type lineageReader interface {
	LineageWithSplits(ctx context.Context, n int, memo map[int]issue.Ancestor, splitParents map[int]int) ([]issue.Ancestor, error)
}

// Lineages is what a poll's issues inherit from the epics above them.
type Lineages struct {
	Issues     map[int]issue.Ancestor   // the open issues and the parents read above them
	Ancestors  map[int][]issue.Ancestor // the open epics above each open issue
	BlockedBy  map[int][]int            // each issue's blockers among Issues
	Inherited  map[int]bool             // an ancestor's blocker holds the issue
	Unreadable map[int]bool             // the issue's parents could not be read
}

// ReadLineages walks up from each open issue. It replaces each issue's entry in
// blockersOf with its own blockers and those its ancestors hold it by.
func ReadLineages(ctx context.Context, r lineageReader, log *slog.Logger, open []github.Issue,
	blockersOf map[int][]github.Issue, splitParents map[int]int,
) Lineages {
	l := Lineages{
		Issues:     map[int]issue.Ancestor{},
		Ancestors:  map[int][]issue.Ancestor{},
		BlockedBy:  map[int][]int{},
		Inherited:  map[int]bool{},
		Unreadable: map[int]bool{},
	}
	for _, i := range open {
		l.Issues[i.Number] = issue.Ancestor{Issue: i, Blockers: blockersOf[i.Number]}
	}
	for _, i := range open {
		n := i.Number
		ancestors, err := r.LineageWithSplits(ctx, i.Parent, l.Issues, splitParents)
		if err != nil {
			log.Error("read parents", "issue", n, "err", err)
			l.Unreadable[n] = true
		}
		l.Ancestors[n] = ancestors
		blockers, more := Inherit(blockersOf[n], ancestors)
		if more {
			l.Inherited[n] = true
		}
		blockersOf[n] = blockers
		if local := LocalBlockers(blockers, l.Issues); len(local) > 0 {
			l.BlockedBy[n] = local
		}
	}
	return l
}

// EpicOf maps each issue to its nearest open epic ancestor that selects admits.
func (l Lineages) EpicOf(selects func(github.Issue) bool) map[int]int {
	epicOf := map[int]int{}
	for n, ancestors := range l.Ancestors {
		for _, a := range ancestors {
			if issue.IsEpic(a.Issue) && selects(a.Issue) {
				epicOf[n] = a.Issue.Number
				break
			}
		}
	}
	return epicOf
}

// SubIssueEdges is BlockedBy with each open parent also waiting on its
// sub-issues among open.
func (l Lineages) SubIssueEdges(open []github.Issue) map[int][]int {
	return WithSubIssueEdges(l.BlockedBy, open, func(n int) bool {
		p, ok := l.Issues[n]
		return ok && p.Issue.State == "open" && issue.IsParent(p.Issue)
	})
}
