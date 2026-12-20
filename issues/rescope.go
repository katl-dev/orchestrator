package issues

import (
	"fmt"
	"slices"
	"strings"
)

// ValidateCeilingSplit checks the transfer of an acceptance criterion from
// the source body to the first part. Callers supply bodies with controller
// metadata removed and check the source revision before writing. The triager
// judges whether the two scopes are independently testable.
func ValidateCeilingSplit(source, part, remainder, movedOutcome, requiredSection string) error {
	if !hasCriteriaText(strings.TrimSpace(movedOutcome)) {
		return fmt.Errorf("split requires a nonempty moved outcome")
	}
	if slices.Equal(strings.Fields(source), strings.Fields(remainder)) {
		return fmt.Errorf("split leaves the source scope unchanged")
	}
	if !readSection(source, requiredSection).containsOutcome(movedOutcome) {
		return fmt.Errorf("moved outcome must quote the source's %q criteria verbatim", requiredSection)
	}
	if !readSection(part, requiredSection).containsOutcome(movedOutcome) {
		return fmt.Errorf("first part must include the moved outcome in its %q criteria", requiredSection)
	}
	left := readSection(remainder, requiredSection)
	if !left.ok {
		return fmt.Errorf("remainder must have substantive %q criteria", requiredSection)
	}
	if left.containsOutcome(movedOutcome) {
		return fmt.Errorf("remainder must omit the moved outcome from its %q criteria", requiredSection)
	}
	return nil
}

func (s issueSection) containsOutcome(outcome string) bool {
	return s.ok && slices.ContainsFunc(s.criteria, func(criteria string) bool {
		return strings.Contains(criteria, outcome)
	})
}
