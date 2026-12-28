package spread

import (
	"fmt"
	"slices"
	"strings"

	"github.com/katl-dev/orchestrator/issues"
)

const coverageMatchLimit = 5

// CoverageMatches selects the only issue numbers covered_by accepts. The
// corpus holds only admitted open issues. Related issues come first in the
// caller's order, followed by ranked matches at or above the floor. Seter
// and Kindling share this policy.
func CoverageMatches(scorer *issues.Scorer, corpus map[int]issues.Text, query issues.Text, related []int, floor float64) []int {
	var numbers []int
	offer := func(number int) {
		if _, admitted := corpus[number]; admitted && !slices.Contains(numbers, number) && len(numbers) < coverageMatchLimit {
			numbers = append(numbers, number)
		}
	}
	for _, number := range related {
		offer(number)
	}
	for _, match := range scorer.Rank(query, -1) {
		if match.Score < floor || len(numbers) >= coverageMatchLimit {
			break
		}
		offer(match.Number)
	}
	return numbers
}

// CoverageQuery describes the head candidate for issue matching.
func (c Candidate) CoverageQuery() issues.Text {
	query := issues.Text{Title: "Repeated edit " + c.Edit.Before + " " + c.Edit.After, Body: strings.Join(c.Paths, " ")}
	if c.Kind == AuthorDecision {
		query.Title = c.Decision
	}
	return query
}

// CoverageQuery describes the window candidate at its pinned end for issue matching.
func (k Key) CoverageQuery(end string) issues.Text {
	var paths []string
	for _, name := range k.Names(end) {
		paths = append(paths, name.Path)
	}
	return issues.Text{Title: fmt.Sprintf("%s %s spread", k.Measure, k.Class), Body: strings.Join(paths, " ")}
}
