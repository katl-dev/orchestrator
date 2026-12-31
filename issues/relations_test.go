package issues

import (
	"slices"
	"testing"
)

func TestNamedPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		line  string
		issue int
		want  []int
	}{
		{"", 0, nil},
		{"Need #9", 8, []int{8}},
		{"Blocked by #9, #8, #9, #7, #0: See #10", 8, []int{8, 9}},
		{"Blocked by #9: waiting", 7, []int{9}},
		{"Blocked by #9, #999999999999999999999999999999: waiting", 0, []int{9}},
		{"Blocked by #9,#10: waiting", 0, nil},
		{"Waiting. Blocked by #9: waiting", 0, nil},
	} {
		if got := NamedPrerequisites(tc.line, tc.issue, 7); !slices.Equal(got, tc.want) {
			t.Errorf("NamedPrerequisites(%q, %d, 7) = %v, want %v", tc.line, tc.issue, got, tc.want)
		}
	}
}
