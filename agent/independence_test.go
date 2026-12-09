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
	list := []string{"one/a/low", "two/c/low", "one/b/low", "two/d/low"}
	sameFamily := []string{"one/a/low", "two/c/low"}
	by := func(p string) *string { return &p }

	for _, tc := range []struct {
		name     string
		profiles []string
		author   *string
		previous string
		want     string // empty means the list is empty and selection fails
	}{
		{"author of the first family", list, by("two/c/low"), "", "one/b/low"},
		{"author of the second family", list, by("two/d/low"), "", "one/a/low"},
		{"eligible previous is kept", list, by("two/c/low"), "two/d/low", "two/d/low"},
		{"previous became ineligible", list, by("two/d/low"), "one/b/low", "one/a/low"},
		{"unlisted previous is dropped", list, by("two/c/low"), "gone/e/low", "one/b/low"},
		{"no attempt wrote the head", list, nil, "two/d/low", "one/a/low"},
		{"author alias removed", list, by("gone/e/low"), "one/b/low", "one/a/low"},
		{"empty author profile", list, by(""), "", "one/a/low"},
		{"fallback keeps previous", sameFamily, by("one/a/low"), "two/c/low", "two/c/low"},
		{"fallback drops unlisted previous", sameFamily, by("one/a/low"), "one/b/low", "one/a/low"},
		{"unresolvable candidate is skipped", []string{"gone/e/low", "one/b/low"}, by("one/a/low"), "", "one/b/low"},
		{"fallback skips unresolved profiles", []string{"gone/e/low", "two/c/low"}, by("one/a/low"), "gone/e/low", "two/c/low"},
		{"all candidates unresolved", []string{"gone/e/low", "gone/f/low"}, by("one/a/low"), "gone/f/low", "gone/e/low"},
		{"empty list", nil, by("one/a/low"), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := agent.SelectIndependent(tc.profiles, tc.author, tc.previous, family)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Errorf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestRelateFamilies(t *testing.T) {
	families := map[string]string{"one/a/low": "x", "two/c/low": "x", "one/b/low": "y"}
	family := func(p string) string { return families[p] }
	author, removed := "one/a/low", "gone/e/low"
	for _, tc := range []struct {
		name   string
		author *string
		judge  string
		want   agent.Relation
	}{
		{"same family across harnesses", &author, "two/c/low", agent.SameFamily},
		{"other family on the same harness", &author, "one/b/low", agent.Independent},
		{"no author", nil, "one/a/low", agent.Independent},
		{"unknown author", &removed, "one/a/low", agent.AuthorUnknown},
		{"unknown judge", &author, removed, agent.AuthorUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := agent.RelateFamilies(tc.author, tc.judge, family); got != tc.want {
				t.Errorf("relation = %v, want %v", got, tc.want)
			}
		})
	}
}
