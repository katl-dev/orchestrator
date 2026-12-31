package issues

import (
	"maps"
	"slices"
)

// ScopeIssue is what the Scope controller derives about one open issue. The
// caller turns labels, priorities and GitHub's links into these fields, so
// nothing here names a label or a priority prefix.
type ScopeIssue struct {
	Number int
	Kind   string
	// Milestone is the number of the issue's milestone, 0 for none.
	Milestone int
	// Selected means the issue carries a selecting label.
	Selected bool
	// Admitted means the issue's text is admitted, by the rule for issue titles
	// and bodies in docs/design/delivery.md, "What a model may read": it
	// checks who authored the issue and last wrote each field, or whether a
	// qualifying readiness label was applied after both were last written. A
	// trusted author or a readiness label alone is not enough.
	Admitted bool
	// Skipped means the maintainer excluded the issue from the control loop.
	Skipped bool
	// Held means the issue is in Action needed.
	Held bool
	// TopPriority means the issue is at the top priority.
	TopPriority bool
	// InFlight means a WorkItem from the issue is in flight.
	InFlight bool
	// Blockers are the issues this one waits on. A number absent from the
	// open issues is closed and is ignored.
	Blockers []int
}

// ScopeResult is the outcome of [Scope].
type ScopeResult struct {
	// Admissible lists, in ascending order, the issues the Scope controller
	// may admit. A held issue is in it: the state machine keeps it waiting.
	Admissible []int
	// Dry reports that the named milestone has no workable issue and nothing
	// from it or its blockers in flight. It is never set without a named
	// milestone.
	Dry bool
}

// Scope selects the issues the Scope controller may admit while seter works a
// named milestone (docs/design/releases.md, "Working a named milestone").
//
// open holds every open issue. named reports whether the target names a
// milestone, and milestone is that milestone's number, 0 when no open
// milestone carries the title. With a milestone named but unresolved, no
// issue is in it, though issues without a milestone also carry 0.
func Scope(open []ScopeIssue, named bool, milestone int) ScopeResult {
	byNumber := make(map[int]ScopeIssue, len(open))
	for _, issue := range open {
		byNumber[issue.Number] = issue
	}
	// A selected issue is a candidate for the top priority and the milestone;
	// a blocker needs only to be admissible.
	admissible := func(i ScopeIssue) bool { return i.Admitted && !i.Skipped }

	if !named {
		var result ScopeResult
		for _, issue := range open {
			if issue.Selected && admissible(issue) {
				result.Admissible = append(result.Admissible, issue.Number)
			}
		}
		slices.Sort(result.Admissible)
		return result
	}

	admitted := map[int]bool{}
	var walk []int
	if milestone != 0 {
		for _, issue := range open {
			if issue.Milestone == milestone && issue.Selected && admissible(issue) {
				admitted[issue.Number] = true
				walk = append(walk, issue.Number)
			}
		}
	}
	// A seen set ends the walk on a cycle.
	for len(walk) > 0 {
		n := walk[len(walk)-1]
		walk = walk[:len(walk)-1]
		for _, b := range byNumber[n].Blockers {
			blocker, isOpen := byNumber[b]
			if !isOpen || admitted[b] || !admissible(blocker) {
				continue
			}
			admitted[b] = true
			walk = append(walk, b)
		}
	}
	for _, issue := range open {
		if issue.TopPriority && issue.Selected && admissible(issue) {
			admitted[issue.Number] = true
		}
	}

	workable := map[int]bool{}
	for changed := true; changed; {
		changed = false
		for n := range admitted {
			if workable[n] || byNumber[n].Held {
				continue
			}
			waiting := false
			ready := false
			for _, b := range byNumber[n].Blockers {
				if _, isOpen := byNumber[b]; !isOpen {
					continue
				}
				waiting = true
				if workable[b] {
					ready = true
				}
			}
			if !waiting || ready {
				workable[n] = true
				changed = true
			}
		}
	}

	result := ScopeResult{Admissible: slices.Sorted(maps.Keys(admitted)), Dry: true}
	if milestone == 0 {
		return result
	}
	// Admitted blockers in the milestone count as well as its selected issues:
	// a design issue placed there is worked when it blocks selected work.
	for n := range admitted {
		if byNumber[n].Milestone == milestone && workable[n] {
			result.Dry = false
		}
	}
	// Work in flight finishes whatever the issue's labels have become since,
	// so the walk from the milestone's issues ignores admission.
	inFlight := map[int]bool{}
	for _, issue := range open {
		if issue.Milestone == milestone {
			inFlight[issue.Number] = true
			walk = append(walk, issue.Number)
		}
	}
	for len(walk) > 0 {
		n := walk[len(walk)-1]
		walk = walk[:len(walk)-1]
		if byNumber[n].InFlight {
			result.Dry = false
		}
		for _, b := range byNumber[n].Blockers {
			if _, isOpen := byNumber[b]; isOpen && !inFlight[b] {
				inFlight[b] = true
				walk = append(walk, b)
			}
		}
	}
	return result
}

// Filed names why the App files an issue, which decides its milestone.
type Filed int

const (
	// FiledFound is work found along the way that no open issue waits on: a
	// follow-up, an architecture review's issue, a journey surprise or gap, a
	// flake.
	FiledFound Filed = iota
	// FiledBlocker is an issue that triage or a spike's grooming files for the
	// source to wait on.
	FiledBlocker
	// FiledDraft is a draft of a design issue or spike.
	FiledDraft
	// FiledDefect is an issue triage files at the top priority for a defect
	// that fails a check on the default branch.
	FiledDefect
)

// FilingMilestone gives the milestone of an issue the App files, by the table
// of docs/design/releases.md, "What it files, and where". source is the
// source issue's milestone and milestone is the named one, 0 for none; the
// result 0 means no milestone.
func FilingMilestone(kind Filed, source, milestone int) int {
	if milestone == 0 {
		return source
	}
	if kind == FiledDefect {
		return milestone
	}
	if source != milestone {
		return source
	}
	switch kind {
	case FiledBlocker, FiledDraft:
		return milestone
	}
	return 0
}
