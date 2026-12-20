package spread

import "testing"

// Reject admission that ignores JSON escaping or commas, rejects an exact
// fit, or spends any of the budget on an element that does not fit.
func TestElementBudgetAdmit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		value     string
		remaining int
		admitted  bool
		want      int
	}{
		{name: "exact fit", value: "x", remaining: 4, admitted: true, want: 0},
		{name: "escaped exact fit", value: "\u0001", remaining: 9, admitted: true, want: 0},
		{name: "one byte over", value: "\u0001", remaining: 8, admitted: false, want: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := elementBudget{remaining: tc.remaining}
			if got := budget.admit(tc.value); got != tc.admitted || budget.remaining != tc.want {
				t.Fatalf("admitted %t, remaining %d, want %t and %d", got, budget.remaining, tc.admitted, tc.want)
			}
			if !tc.admitted {
				if !budget.admit("x") || budget.remaining != 4 {
					t.Fatalf("smaller element after rejection: remaining %d, want 4", budget.remaining)
				}
			}
		})
	}
}

// The base must be charged at its encoded size, with an exact fit allowed.
func TestNewElementBudget(t *testing.T) {
	base := struct{ Path string }{Path: "x"}
	size := len(`{"Path":"x"}`)
	exact := newElementBudget(size, base)
	if exact.overdrawn() || exact.remaining != 0 {
		t.Fatalf("exact fit: remaining %d, overdrawn %t", exact.remaining, exact.overdrawn())
	}
	over := newElementBudget(size-1, base)
	if !over.overdrawn() || over.remaining != -1 {
		t.Fatalf("one byte over: remaining %d, overdrawn %t", over.remaining, over.overdrawn())
	}
}

// The equal share must fit the full array including delimiters, without
// leaving enough unused space to increase each element's share by a byte.
func TestEvidenceAllowance(t *testing.T) {
	for _, count := range []int{1, 5} {
		allowance := evidenceAllowance(count)
		if count*(allowance+1)+1 > evidenceBytes || count*(allowance+2)+1 <= evidenceBytes {
			t.Fatalf("allowance %d for %d elements does not fill the JSON budget", allowance, count)
		}
	}
}
