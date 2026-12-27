package issues

import (
	"strings"
	"testing"
)

// Reject literal comparisons, whitespace-only normalization, and matches
// that accept a substring or a change in wording.
func TestSameOutcome(t *testing.T) {
	const quote = "A user can export a report."
	const wrapped = "A user can export\n  a report."
	for _, tc := range []struct {
		name, a, b string
		want       bool
	}{
		{"wrapped first", wrapped, quote, true},
		{"wrapped second", quote, wrapped, true},
		{"list marker", "- " + quote, quote, true},
		{"empty", "", quote, false},
		{"substring", quote, "A user can export a report. The export is logged.", false},
		{"changed word", quote, "A user can print a report.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameOutcome(tc.a, tc.b); got != tc.want {
				t.Errorf("SameOutcome(%q, %q) = %t, want %t", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

// Reject a validator that accepts an unchanged scope, searches the whole body
// for the quote, or permits either side of the split to lack its criteria.
func TestValidateCeilingSplit(t *testing.T) {
	const (
		moved     = "A user can export a report."
		remaining = "A user can print a report."
		source    = "Export and print.\n\n**Done when:**\n- " + moved + "\n- " + remaining
		part      = "Export.\n\n**Done when:** " + moved
		remainder = "Print.\n\n**Done when:** " + remaining
	)
	for _, tc := range []struct {
		name, source, part, remainder, quote, section, refusal string
	}{
		{"Done when", source, part, remainder, moved, "Done when", ""},
		{
			"Acceptance criteria heading",
			"## Acceptance criteria\n- " + moved + "\n- " + remaining,
			"## Acceptance criteria\n- " + moved,
			"### acceptance criteria ###\n- " + remaining, moved, "Acceptance criteria", "",
		},
		{
			"configured custom section",
			"**Verify:**\n- " + moved + "\n- " + remaining,
			"**Verify:** " + moved, "## Verify\n" + remaining, moved, "Verify", "",
		},
		{"metadata-only rewrite after caller strips metadata", source, part, "\n" + source + "\n", moved, "Done when", "unchanged"},
		{"empty quote", source, part, remainder, "", "Done when", "nonempty"},
		{"whitespace quote", source, part, remainder, " \t\n", "Done when", "nonempty"},
		{"list marker quote", source, part, remainder, "-", "Done when", "nonempty"},
		{"invented quote", source, part, remainder, "A user can email a report.", "Done when", "source"},
		{"quote outside source section", moved + "\n\n**Done when:** " + remaining, part, remainder, moved, "Done when", "source"},
		{"quote after source section", "**Done when:** " + remaining + "\n**Design:** " + moved, part, remainder, moved, "Done when", "source"},
		{"quote inside source fence", "**Done when:** " + remaining + "\n```\n" + moved + "\n```", part, remainder, moved, "Done when", "source"},
		{"part missing outcome", source, "**Done when:** " + remaining, remainder, moved, "Done when", "first part"},
		{"quote outside part section", source, moved + "\n\n**Done when:** " + remaining, remainder, moved, "Done when", "first part"},
		{"remainder retains outcome", source, part, "Different scope.\n**Done when:** " + moved + "\n- " + remaining, moved, "Done when", "omit"},
		{"remainder lacks section", source, part, remaining, moved, "Done when", "substantive"},
		{"remainder empty criteria", source, part, "**Done when:**\n\n**Design:** " + remaining, moved, "Done when", "substantive"},
		{"remainder list markers only", source, part, "**Done when:**\n-\n1.", moved, "Done when", "substantive"},
		{"remainder fenced criteria only", source, part, "**Done when:**\n~~~\n" + remaining + "\n~~~", moved, "Done when", "substantive"},
		{"quote in remainder outside acceptance section", source, part, remainder + "\n**Design:** " + moved, moved, "Done when", ""},
		{
			"source hard wraps outcome",
			"## Acceptance criteria\n- A user can export\n  a report.\n- " + remaining,
			"## Acceptance criteria\n- " + moved,
			"## Acceptance criteria\n- " + remaining, moved, "Acceptance criteria", "",
		},
		{"part hard wraps outcome", source, "**Done when:**\n1. A user can export\n   a report.", remainder, moved, "Done when", ""},
		{"quote itself wraps", source, part, remainder, "A user can export\n  a report.", "Done when", ""},
		{"distinct remaining outcome contains quote", source, part, "**Done when:** The log contains the message \"" + moved + "\"", moved, "Done when", ""},
		{
			"distinct remaining outcome starts with quote", source, part,
			"**Done when:** A user can export a report template.", "A user can export a report", "Done when", "",
		},
		{"remainder retains wrapped outcome", source, part, "**Done when:**\n* " + remaining + "\n* A user can export\n  a report.", moved, "Done when", "omit"},
		{"remainder retains checklist outcome", source, part, "**Done when:**\n- [ ] " + moved + "\n- [x] " + remaining, moved, "Done when", "omit"},
		{"remainder checklist markers only", source, part, "**Done when:**\n- [ ]\n- [x]", moved, "Done when", "substantive"},
		{"remainder retains standalone sentence", source, part, "**Done when:** " + remaining + " " + moved, moved, "Done when", "omit"},
		{"remainder retains quote without terminal punctuation", source, part, part, "A user can export a report", "Done when", "omit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateCeilingSplit(tc.source, tc.part, tc.remainder, tc.quote, tc.section)
			if tc.refusal == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Errorf("error = %v, want refusal containing %q", err, tc.refusal)
			}
		})
	}
}
