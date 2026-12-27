package issues

import (
	"fmt"
	"slices"
	"strings"
)

// SameOutcome compares two quotes using the same normalization that
// ValidateCeilingSplit applies to the moved outcome.
func SameOutcome(a, b string) bool {
	return criterionText(a) == criterionText(b)
}

// ValidateCeilingSplit checks the transfer of an acceptance criterion from
// the source body to the first part. Callers supply bodies with controller
// metadata removed and check the source revision before writing. The triager
// judges whether the two scopes are independently testable.
func ValidateCeilingSplit(source, part, remainder, movedOutcome, requiredSection string) error {
	outcome := criterionText(movedOutcome)
	if !hasCriteriaText(outcome) {
		return fmt.Errorf("split requires a nonempty moved outcome")
	}
	if slices.Equal(strings.Fields(source), strings.Fields(remainder)) {
		return fmt.Errorf("split leaves the source scope unchanged")
	}
	if !readSection(source, requiredSection).containsOutcome(outcome) {
		return fmt.Errorf("moved outcome must quote the source's %q criteria verbatim", requiredSection)
	}
	if !readSection(part, requiredSection).containsOutcome(outcome) {
		return fmt.Errorf("first part must include the moved outcome in its %q criteria", requiredSection)
	}
	left := readSection(remainder, requiredSection)
	if !left.ok || len(left.criteria) == 0 {
		return fmt.Errorf("remainder must have substantive %q criteria", requiredSection)
	}
	if slices.ContainsFunc(left.criteria, func(criterion string) bool {
		return retainsOutcome(criterion, outcome)
	}) {
		return fmt.Errorf("remainder must omit the moved outcome from its %q criteria", requiredSection)
	}
	return nil
}

// retainsOutcome looks for a complete item or standalone sentence. A
// substring inside a different outcome is an overlap for the triager to judge.
func retainsOutcome(criterion, outcome string) bool {
	for from := 0; from < len(criterion); {
		index := strings.Index(criterion[from:], outcome)
		if index < 0 {
			return false
		}
		start := from + index
		end := start + len(outcome)
		atStart := start == 0 || start >= 2 && criterion[start-1] == ' ' && sentencePunctuation(criterion[start-2])
		atEnd := end == len(criterion) ||
			criterion[end] == ' ' && sentencePunctuation(outcome[len(outcome)-1]) ||
			sentencePunctuation(criterion[end]) && (end+1 == len(criterion) || criterion[end+1] == ' ')
		if atStart && atEnd {
			return true
		}
		from = start + 1
	}
	return false
}

func sentencePunctuation(b byte) bool {
	return b == '.' || b == '!' || b == '?'
}

func (s issueSection) containsOutcome(outcome string) bool {
	return s.ok && slices.ContainsFunc(s.criteria, func(criteria string) bool {
		return strings.Contains(criteria, outcome)
	})
}
