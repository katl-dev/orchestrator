package backlog

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func labelled(n int, labels ...string) github.Issue {
	i := github.Issue{Number: n}
	for _, l := range labels {
		i.Labels = append(i.Labels, github.Label{Name: l})
	}
	return i
}

// Reject reading priority labels when an issue has no priority field value.
func TestPriorityLabelsDoNotAffectRank(t *testing.T) {
	older := labelled(1)
	for _, ghIssue := range []github.Issue{
		labelled(2, "priority/p0"),
		labelled(3, "priority/p0", "priority/p1", "priority/p2"),
	} {
		if got := ExplicitPriority(ghIssue); got != Unprioritised {
			t.Errorf("issue #%d has priority %v, want unprioritised", ghIssue.Number, got)
		}
		keys := Keys([]github.Issue{ghIssue, older}, nil, nil, nil)
		rank := keys[ghIssue.Number]
		if rank.Priority != Unprioritised || !keys[older.Number].Before(rank) {
			t.Errorf("issue #%d ranks as %+v, want unprioritised after #%d", ghIssue.Number, rank, older.Number)
		}
	}
}

func TestDependants(t *testing.T) {
	var issues []github.Issue
	selected := map[int]bool{}
	for _, n := range []int{4, 5, 6, 9, 10, 11, 12} {
		issues = append(issues, labelled(n))
		selected[n] = true
	}
	keys := Keys(issues, selected, nil, map[int][]int{5: {9}, 6: {5}, 10: {4}, 11: {12}, 12: {11}})
	for n, want := range map[int]int{9: 2, 5: 1, 4: 1, 11: 1, 12: 1} {
		if got := keys[n].Unblocks; got != want {
			t.Errorf("#%d has %d dependants, want %d", n, got, want)
		}
	}
}

// W waits on the parent P, so its sub-issue S1 is what W waits for and ranks
// ahead of S2, which nothing waits on. S1 is the newer issue, so only the link
// ranks it first.
func TestSubIssuesRankByWhatWaitsOnTheirParent(t *testing.T) {
	const parent, waiter, other, sub = 5, 6, 8, 9
	subIssue := labelled(sub)
	subIssue.Parent = parent
	selected := []github.Issue{labelled(parent), labelled(waiter), labelled(other), subIssue}
	blockedBy := map[int][]int{waiter: {parent}}

	isParentNumber := func(n int) bool { return n == parent }
	edges := WithSubIssueEdges(blockedBy, selected, isParentNumber)
	keys := Keys(selected, map[int]bool{waiter: true}, nil, edges)

	if !keys[sub].Before(keys[other]) {
		t.Errorf("sub-issue %+v does not rank before the unrelated %+v", keys[sub], keys[other])
	}
	if len(blockedBy[parent]) != 0 {
		t.Errorf("the input map gained edges: %v", blockedBy)
	}

	// An issue that is not a parent does not wait on its sub-issues, so
	// nothing ranks the sub-issue by what waits on it.
	if edges := WithSubIssueEdges(blockedBy, selected, func(int) bool { return false }); len(edges[parent]) != 0 {
		t.Errorf("a non-parent gained edges %v", edges[parent])
	}
}
