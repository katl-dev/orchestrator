package answers_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// An excerpt must preserve whitespace, even at the ends of a file.
func TestExcerptPreservesWhitespace(t *testing.T) {
	r := gitwstest.NewRepo(t)
	const contents = "  package example\n\t// Deliberate duplication: see b.go.  \n\n"
	head := r.Commit("feature", map[string]string{"pkg/a.go": contents}, "site")
	r.Fetch()

	got, err := answers.Excerpt(context.Background(), r.WS, head, issue.Range{Path: "pkg/a.go", Line: 1, Lines: 3})
	if err != nil || got != contents {
		t.Errorf("excerpt = %q, %v, want %q", got, err, contents)
	}
}

func TestNeedValidation(t *testing.T) {
	tests := []struct {
		name, role string
		change     func(*ledger.Need)
	}{
		{"empty summary", config.RoleImplementer, func(n *ledger.Need) { n.Summary = "" }},
		{"long summary", config.RoleImplementer, func(n *ledger.Need) { n.Summary = strings.Repeat("é", 121) }},
		{"multiline summary", config.RoleImplementer, func(n *ledger.Need) { n.Summary = "one\ntwo" }},
		{"empty what", config.RoleImplementer, func(n *ledger.Need) { n.What = "" }},
		{"long what", config.RoleImplementer, func(n *ledger.Need) { n.What = strings.Repeat("w", 4001) }},
		{"empty why", config.RoleImplementer, func(n *ledger.Need) { n.Why = "" }},
		{"long why", config.RoleImplementer, func(n *ledger.Need) { n.Why = strings.Repeat("w", 4001) }},
		{"no tools", config.RoleImplementer, func(n *ledger.Need) { n.Tools = nil }},
		{"option as tool", config.RoleImplementer, func(n *ledger.Need) { n.Tools = []string{"-rf"} }},
		{"spaces in tool", config.RoleImplementer, func(n *ledger.Need) { n.Tools = []string{"a b"} }},
		{"resolver environment", config.RoleResolver, func(*ledger.Need) {}},
		{"planner handover", config.RolePlanner, func(n *ledger.Need) { n.Kind, n.State, n.Suggest = ledger.NeedHandover, "test fails", "retry" }},
		{"handover without state", config.RoleImplementer, func(n *ledger.Need) { n.Kind, n.Suggest = ledger.NeedHandover, "retry" }},
		{"handover without suggestion", config.RoleDesigner, func(n *ledger.Need) { n.Kind, n.State = ledger.NeedHandover, "test fails" }},
		{"unknown category", config.RoleFixer, func(n *ledger.Need) { n.Kind, n.Category, n.Do = ledger.NeedMaintainer, "other", "act" }},
		{"empty maintainer steps", config.RoleFixer, func(n *ledger.Need) { n.Kind, n.Category = ledger.NeedMaintainer, "access" }},
		{"unknown kind", config.RoleImplementer, func(n *ledger.Need) { n.Kind = "other" }},
	}
	valid := environmentNeed()
	valid.Summary = strings.Repeat("é", 120)
	if problems := answers.ValidateNeed(config.RoleImplementer, valid); len(problems) != 0 {
		t.Fatalf("valid environment need refused: %v", problems)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			n := environmentNeed()
			tc.change(&n)
			if problems := answers.ValidateNeed(tc.role, n); len(problems) == 0 {
				t.Errorf("accepted an invalid need: %+v", n)
			}
		})
	}
}

func TestValidatePlannerSplitNeed(t *testing.T) {
	valid := plannerSplitNeed()
	if problems := answers.ValidateNeed(config.RolePlanner, valid); len(problems) != 0 {
		t.Fatalf("valid planner split refused: %v", problems)
	}
	for _, tc := range []struct {
		name, role string
		change     func(*ledger.Need)
	}{
		{"missing first part", config.RolePlanner, func(n *ledger.Need) { n.What = "" }},
		{"missing remainder", config.RolePlanner, func(n *ledger.Need) { n.State = "" }},
		{"implementer split", config.RoleImplementer, func(*ledger.Need) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := valid
			tc.change(&n)
			if problems := answers.ValidateNeed(tc.role, n); len(problems) == 0 {
				t.Errorf("accepted an invalid split from %s: %+v", tc.role, n)
			}
		})
	}
}

// Wrong implementations: a key that is zero-based, one that is dropped, and
// one that names a later or unknown follow-up, which would be filed under the
// wrong parent or none.
func TestTranslateFollowUpsRefusesKeysThatNameNoEarlierFollowUp(t *testing.T) {
	task := func(key string) answers.FollowUp {
		return answers.FollowUp{Key: key, Title: key, Body: key, Kind: issue.DraftTask, Areas: []string{}}
	}
	withAfter := func(f answers.FollowUp, keys ...string) answers.FollowUp { f.After = keys; return f }
	withParent := func(f answers.FollowUp, key string) answers.FollowUp { f.ParentDraft = &key; return f }
	for _, tt := range []struct {
		name string
		in   []answers.FollowUp
		want string
	}{
		{"a later key in after", []answers.FollowUp{task("a"), withAfter(task("b"), "c"), task("c")}, `follow_ups[1].after[0]: "c" names no earlier follow-up`},
		{"its own key in after", []answers.FollowUp{withAfter(task("a"), "a")}, `follow_ups[0].after[0]: "a" names no earlier follow-up`},
		{"an unknown parent_draft", []answers.FollowUp{task("a"), withParent(task("b"), "x")}, `follow_ups[1].parent_draft: "x" names no earlier follow-up`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			drafts, problems := answers.TranslateFollowUps("follow_ups", tt.in, nil)
			if drafts != nil || len(problems) != 1 || problems[0] != tt.want {
				t.Errorf("drafts %v, problems %q, want %q", drafts, problems, tt.want)
			}
		})
	}
}

// Wrong implementations: the p0 rule reading a field the template lacks, and
// one that marks every follow-up.
func TestFollowUpsNamingKindlingAreMarked(t *testing.T) {
	in := []answers.FollowUp{
		{Key: "a", Title: "Change kindling/internal/control", Body: "b", Kind: issue.DraftTask},
		{Key: "b", Title: "t", Body: "Touches kindling/README.md", Kind: issue.DraftTask},
		{Key: "c", Title: "Change the roles", Body: "Touches roles/ only", Kind: issue.DraftTask},
	}
	drafts, problems := answers.TranslateFollowUps("follow_ups", in, nil)
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	got := []bool{drafts[0].KindlingChange, drafts[1].KindlingChange, drafts[2].KindlingChange}
	if !slices.Equal(got, []bool{true, true, false}) {
		t.Errorf("kindling_change = %v", got)
	}
}

func environmentNeed() ledger.Need {
	return ledger.Need{
		Kind:    ledger.NeedEnvironment,
		Summary: "Two commands are missing",
		What:    "Added them to the shell declaration.",
		Why:     "The turn needs the shell reloaded.",
		Tools:   []string{"bash", "kindling-test-tool"},
	}
}

func plannerSplitNeed() ledger.Need {
	return ledger.Need{
		Kind:    ledger.NeedSplit,
		Summary: "Extract the lease parser",
		What:    "Read lease files.\n\n**Done when:** malformed leases are rejected.\n\n**Design:** docs/design/issues.md\n",
		State:   "Use the parser in the queue and expire leases.",
		Why:     "The parser can be tested and merged before the queue calls it.",
		Tools:   []string{},
	}
}
