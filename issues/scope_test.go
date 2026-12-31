package issues

import (
	"slices"
	"testing"
)

const named = 7

// sel is a selected, admitted issue.
func sel(n, milestone int, blockers ...int) ScopeIssue {
	return ScopeIssue{Number: n, Milestone: milestone, Selected: true, Admitted: true, Blockers: blockers}
}

func TestScopeWithoutMilestoneAdmitsEverySelectedIssue(t *testing.T) {
	skipped := sel(3, 0)
	skipped.Skipped = true
	untrusted := sel(4, 0)
	untrusted.Admitted = false
	unselected := sel(5, 0)
	unselected.Selected = false
	got := Scope([]ScopeIssue{sel(2, 9), sel(1, 0), skipped, untrusted, unselected}, false, 0)
	if want := []int{1, 2}; !slices.Equal(got.Admissible, want) || got.Dry {
		t.Fatalf("Scope = %+v, want admissible %v and not dry", got, want)
	}
}

func TestScopeAdmitsOutsideIssuesOnlyAsBlockersOrTopPriority(t *testing.T) {
	top := sel(20, 0)
	top.TopPriority = true
	topUntrusted := sel(21, 0)
	topUntrusted.TopPriority = true
	topUntrusted.Admitted = false
	skippedBlocker := sel(5, 0)
	skippedBlocker.Skipped = true
	unselectedBlocker := sel(6, 0)
	unselectedBlocker.Selected = false
	open := []ScopeIssue{
		sel(1, named, 2, 99, 5, 6), // a closed blocker, 99, is ignored
		sel(2, 0, 3),               // a blocker outside the milestone
		sel(3, 2, 2),               // transitive, and a cycle back to 2
		sel(4, 0),                  // unrelated
		sel(8, 0, 4),               // waits on 4 only; neither is admitted
		skippedBlocker,
		unselectedBlocker,
		top,
		topUntrusted,
	}
	got := Scope(open, true, named)
	if want := []int{1, 2, 3, 6, 20}; !slices.Equal(got.Admissible, want) {
		t.Fatalf("Admissible = %v, want %v", got.Admissible, want)
	}
}

func TestScopeRejectsUntrustedMilestoneIssuesAndBlockers(t *testing.T) {
	root := sel(1, named)
	root.Admitted = false
	blocker := sel(3, 0)
	blocker.Admitted = false
	// Issue 3 is reached only through trusted issue 4, so the walk must check
	// trust beyond the first blocker.
	got := Scope([]ScopeIssue{root, sel(2, named, 4), blocker, sel(4, 0, 3), sel(5, 0, 3)}, true, named)
	if want := []int{2, 4}; !slices.Equal(got.Admissible, want) {
		t.Fatalf("Admissible = %v, want %v", got.Admissible, want)
	}
}

func TestScopeStopsAtAnInadmissibleBlocker(t *testing.T) {
	skipped := sel(2, 0, 3)
	skipped.Skipped = true
	got := Scope([]ScopeIssue{sel(1, named, 2), skipped, sel(3, 0)}, true, named)
	if want := []int{1}; !slices.Equal(got.Admissible, want) {
		t.Fatalf("Admissible = %v, want %v", got.Admissible, want)
	}
}

func TestScopeUnresolvedMilestoneAdmitsOnlyTopPriority(t *testing.T) {
	top := sel(2, 0)
	top.TopPriority = true
	got := Scope([]ScopeIssue{sel(1, 0), top}, true, 0)
	if want := []int{2}; !slices.Equal(got.Admissible, want) || !got.Dry {
		t.Fatalf("Scope = %+v, want admissible %v and dry", got, want)
	}
}

func TestScopeDry(t *testing.T) {
	held := func(i ScopeIssue) ScopeIssue { i.Held = true; return i }
	skipped := func(i ScopeIssue) ScopeIssue { i.Skipped = true; return i }
	inFlight := func(i ScopeIssue) ScopeIssue { i.InFlight = true; return i }
	unselected := func(i ScopeIssue) ScopeIssue { i.Selected = false; return i }
	untrusted := func(i ScopeIssue) ScopeIssue { i.Admitted = false; return i }
	tests := []struct {
		name string
		open []ScopeIssue
		dry  bool
	}{
		{"no issue in the milestone", []ScopeIssue{sel(1, 0)}, true},
		{"a free issue", []ScopeIssue{sel(1, named)}, false},
		{
			"held, skipped and waiting on a held blocker",
			[]ScopeIssue{held(sel(1, named)), skipped(sel(2, named)), sel(3, named, 4), held(sel(4, 0))},
			true,
		},
		{
			"the held blocker has a WorkItem in flight",
			[]ScopeIssue{held(sel(1, named)), skipped(sel(2, named)), sel(3, named, 4), inFlight(held(sel(4, 0)))},
			false,
		},
		{"a held milestone issue has a WorkItem in flight", []ScopeIssue{inFlight(held(sel(1, named)))}, false},
		{
			"a held milestone issue blocked by a design issue in the milestone",
			[]ScopeIssue{held(sel(1, named, 2)), unselected(sel(2, named))},
			false,
		},
		{
			"a held milestone issue blocked by a held design issue",
			[]ScopeIssue{held(sel(1, named, 2)), held(unselected(sel(2, named)))},
			true,
		},
		{"an unselected milestone issue is not workable", []ScopeIssue{unselected(sel(1, named))}, true},
		{"an unselected milestone issue has a WorkItem in flight", []ScopeIssue{inFlight(unselected(sel(1, named)))}, false},
		{
			"a skipped blocker has a WorkItem in flight",
			[]ScopeIssue{held(sel(1, named, 2)), inFlight(skipped(sel(2, 0)))},
			false,
		},
		{
			"a blocker's blocker is in flight though the blocker is skipped",
			[]ScopeIssue{held(sel(1, named, 2)), skipped(sel(2, 0, 3)), inFlight(sel(3, 0))},
			false,
		},
		{"an untrusted milestone issue is not workable", []ScopeIssue{untrusted(sel(1, named))}, true},
		{"an untrusted blocker is not workable", []ScopeIssue{held(sel(1, named, 2)), untrusted(sel(2, 0))}, true},
		{
			"an in-flight issue outside the milestone and its blockers",
			[]ScopeIssue{held(sel(1, named)), inFlight(sel(2, 0))},
			true,
		},
		{"mutual blockers", []ScopeIssue{sel(1, named, 2), sel(2, named, 1)}, true},
		{"one held and one workable blocker", []ScopeIssue{sel(1, named, 2, 3), held(sel(2, 0)), sel(3, 0)}, false},
		{"a workable blocker beyond a waiting one", []ScopeIssue{sel(1, named, 2), sel(2, 0, 3), sel(3, 0)}, false},
		{"a blocker waiting on a held one", []ScopeIssue{sel(1, named, 2), sel(2, 0, 3), held(sel(3, 0))}, true},
		{"only a closed blocker remains", []ScopeIssue{sel(1, named, 99)}, false},
		{"a skipped blocker", []ScopeIssue{sel(1, named, 2), skipped(sel(2, 0))}, true},
		{"workable work outside the milestone does not count", []ScopeIssue{held(sel(1, named)), sel(2, 0)}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Scope(tt.open, true, named); got.Dry != tt.dry {
				t.Fatalf("Dry = %v, want %v", got.Dry, tt.dry)
			}
		})
	}
}

func TestScopeKeepsHeldIssuesAdmissible(t *testing.T) {
	held := sel(1, named)
	held.Held = true
	if got := Scope([]ScopeIssue{held}, true, named); !slices.Equal(got.Admissible, []int{1}) {
		t.Fatalf("Admissible = %v, want the held issue", got.Admissible)
	}
}

func TestFilingMilestone(t *testing.T) {
	tests := []struct {
		name                     string
		kind                     Filed
		source, milestone, ofNew int
	}{
		{"a follow-up of a milestone issue", FiledFound, named, named, 0},
		{"a blocker for a milestone issue", FiledBlocker, named, named, named},
		{"a draft of a milestone design issue", FiledDraft, named, named, named},
		{"a defect from a milestone issue", FiledDefect, named, named, named},
		{"a defect from an issue outside", FiledDefect, 0, named, named},
		{"a defect from another milestone", FiledDefect, 3, named, named},
		{"a blocker for an issue in another milestone", FiledBlocker, 3, named, 3},
		{"a draft for an issue in another milestone", FiledDraft, 3, named, 3},
		{"a follow-up of an issue in another milestone", FiledFound, 3, named, 3},
		{"a blocker for an issue with no milestone", FiledBlocker, 0, named, 0},
		{"a follow-up of an issue with no milestone", FiledFound, 0, named, 0},
		{"no milestone named", FiledBlocker, 3, 0, 3},
		{"no milestone named, defect", FiledDefect, 0, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := FilingMilestone(tt.kind, tt.source, tt.milestone); got != tt.ofNew {
				t.Fatalf("FilingMilestone = %d, want %d", got, tt.ofNew)
			}
		})
	}
}
