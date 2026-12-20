package issues

import "testing"

// Reject rounded comparisons, exclusive limits and ceiling precedence when
// the current cap is already reached.
func TestAssessSpend(t *testing.T) {
	for _, tc := range []struct {
		name                string
		total, ceiling, cap float64
		want                SpendOutcome
	}{
		{"initial ordinary", 0, 5, 20, BelowLimits},
		{"rounds to ceiling", 4.999, 5, 20, BelowLimits},
		{"at ordinary ceiling", 5, 5, 20, AtCeiling},
		{"rounds to cap", 19.999, 5, 20, AtCeiling},
		{"at ordinary cap", 20, 5, 20, AtCap},
		{"below risky ceiling", 9.999, 10, 40, BelowLimits},
		{"at risky ceiling", 10, 10, 40, AtCeiling},
		{"below risky cap", 39.999, 10, 40, AtCeiling},
		{"at risky cap", 40, 10, 40, AtCap},
		{"overshoots both", 41, 10, 40, AtCap},
		{"zero cap stops first grant", 0, 5, 0, AtCap},
		{"lower cap", 3, 5, 3, AtCap},
		{"equal limits", 5, 5, 5, AtCap},
		{"raised current risk retains ceiling", 5, 5, 40, AtCeiling},
		{"lowered current cap wins", 8, 10, 5, AtCap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AssessSpend(tc.total, tc.ceiling, tc.cap); got != tc.want {
				t.Errorf("AssessSpend(%g, %g, %g) = %v, want %v", tc.total, tc.ceiling, tc.cap, got, tc.want)
			}
		})
	}
}
