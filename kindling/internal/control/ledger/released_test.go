package ledger

import (
	"slices"
	"testing"
)

func TestNeedNamedIssues(t *testing.T) {
	for _, tc := range []struct {
		name string
		need Need
		want []int
	}{
		{"summary list", Need{Summary: "Blocked by #30, #31: x"}, []int{30, 31}},
		{"issue and summary without duplicates, zero or itself", Need{Issue: 31, Summary: "Blocked by #7, #30, #31: x"}, []int{31, 30}},
		// A number that the summary mentions elsewhere is not a named blocker.
		{"other summary", Need{Summary: "Needs #30 first"}, nil},
		{"list after the prefix", Need{Summary: "Blocked by #30: see #31"}, []int{30}},
	} {
		if got := tc.need.NamedIssues(7); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
