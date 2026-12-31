package issues

import "testing"

func TestIntroducedBy(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"first matching line", "**Introduced by:** #12\r\n**Introduced by:** #13", 12},
		{"fenced sample", "~~~markdown\n**Introduced by:** #12\n~~~\n**Introduced by:** #13", 13},
		{"inline", "The bug was introduced by #12.\n\x60**Introduced by:** #13\x60", 0},
		{"trailing text", "**Introduced by:** #12 (the first change)", 0},
		{"indentation and space", " **Introduced by:** #12\n**Introduced by:** #13 ", 0},
		{"invalid number", "**Introduced by:** #0\n**Introduced by:** #99999999999999999999999", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IntroducedBy(tc.body); got != tc.want {
				t.Errorf("IntroducedBy(%q) = %d, want %d", tc.body, got, tc.want)
			}
		})
	}
}
