package agent_test

import (
	"testing"

	"github.com/katl-dev/orchestrator/agent"
)

func TestSelectIndependent(t *testing.T) {
	// Families deliberately do not follow harness boundaries.
	families := map[string]string{
		"one/a/low": "x", "one/b/low": "y", "two/c/low": "x", "two/d/low": "y",
	}
	family := func(p string) string { return families[p] }
	list := []string{"one/a/low", "one/b/low", "two/d/low"}
	by := func(p string) *string { return &p }

	for _, tc := range []struct {
		name     string
		profiles []string
		author   *string
		previous string
		want     string // empty means refused
	}{
		{"author of the first family", list, by("two/c/low"), "", "one/b/low"},
		{"author of the second family", list, by("two/d/low"), "", "one/a/low"},
		{"eligible previous is kept", list, by("two/c/low"), "two/d/low", "two/d/low"},
		{"previous became ineligible", list, by("two/d/low"), "one/b/low", "one/a/low"},
		{"unlisted previous is dropped", list, by("two/c/low"), "gone/e/low", "one/b/low"},
		{"no attempt wrote the head", list, nil, "two/d/low", "one/a/low"},
		{"author alias removed", list, by("gone/e/low"), "one/a/low", ""},
		{"empty author profile", list, by(""), "", ""},
		{"no eligible profile", []string{"one/a/low", "two/c/low"}, by("one/a/low"), "two/c/low", ""},
		{"unresolvable candidate is skipped", []string{"gone/e/low", "one/b/low"}, by("one/a/low"), "", "one/b/low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := agent.SelectIndependent(tc.profiles, tc.author, tc.previous, family)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Errorf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
