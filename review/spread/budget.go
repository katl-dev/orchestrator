package spread

import "encoding/json"

// evidenceAllowance divides the JSON budget equally among count elements of
// one top-level array, including each element's share of the delimiters.
func evidenceAllowance(count int) int {
	return (evidenceBytes-1)/count - 1
}

type elementBudget struct{ remaining int }

func newElementBudget(allowance int, base any) elementBudget {
	encoded, _ := json.Marshal(base)
	return elementBudget{remaining: allowance - len(encoded)}
}

func (b elementBudget) overdrawn() bool {
	return b.remaining < 0
}

// admit charges the encoded element and a comma only if it fits. This also
// covers the first element's transition from null to an array. Omission counts
// can only shrink. Evidence values are strings and plain structs.
func (b *elementBudget) admit(v any) bool {
	encoded, _ := json.Marshal(v)
	charge := len(encoded) + 1
	if charge > b.remaining {
		return false
	}
	b.remaining -= charge
	return true
}
