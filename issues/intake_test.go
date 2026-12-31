package issues

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// bugLabels are the fixture issues' labels that mark a bug, as a target's [labels] bug list would.
var bugLabels = []string{"bug", "flaky-test"}

var intakeConfig = Config{
	RequiredSection: "Acceptance criteria",
}

func TestIssueIntakeOptionalSection(t *testing.T) {
	draft := Draft{Text: Text{Title: "Keep a plain body", Body: "Reproduce the original report."}, Kind: "task"}
	out, err := NewIntake(Config{}, nil).Decide(draft, nil)
	if err != nil || !out.File || out.Refused != "" {
		t.Fatalf("optional section decision = %+v, %v, want filing", out, err)
	}
	out, err = NewIntake(intakeConfig, nil).Decide(draft, nil)
	if err != nil || out.File || !strings.Contains(out.Refused, intakeConfig.RequiredSection) {
		t.Fatalf("required section decision = %+v, %v, want a section refusal", out, err)
	}
}

const criteria = "\n\n## Acceptance criteria\n\n- Verify the behavior in the affected workflow."

// Copied from katl-dev/katl cmd/katl-queue/issueintake_test.go at bd9e9acf.
func intakeFixture(t *testing.T) []Issue {
	t.Helper()
	raw, err := os.ReadFile("testdata/intake.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture []struct {
		Issue
		Labels []string
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	issues := make([]Issue, 0, len(fixture))
	for _, entry := range fixture {
		issue := entry.Issue
		issue.Bug = slices.ContainsFunc(entry.Labels, func(label string) bool {
			return slices.Contains(bugLabels, label)
		})
		issues = append(issues, issue)
	}
	return issues
}

func fixtureIssue(t *testing.T, snapshot []Issue, number int) Issue {
	t.Helper()
	for _, issue := range snapshot {
		if issue.Number == number {
			return issue
		}
	}
	t.Fatalf("fixture is missing issue #%d", number)
	return Issue{}
}

func matchNumbers(matches []Match) []int {
	numbers := make([]int, 0, len(matches))
	for _, match := range matches {
		numbers = append(numbers, match.Number)
	}
	return numbers
}

// Copied from katl-dev/katl cmd/katl-queue/issueintake_test.go at bd9e9acf.
func TestIssueIntakeDecisions(t *testing.T) {
	full := intakeFixture(t)
	lease := fixtureIssue(t, full, 862)
	draft := Draft{Text: lease.Text, Kind: "task"}
	draft.Body += criteria
	snapshot := slices.DeleteFunc(slices.Clone(full), func(issue Issue) bool { return issue.Number == 862 })
	in := NewIntake(intakeConfig, snapshot)

	t.Run("strong and reporting floors", func(t *testing.T) {
		out, err := in.Decide(draft, nil)
		if err != nil || out.File || !slices.Equal(matchNumbers(out.Pending), []int{805}) {
			t.Fatalf("decision = %+v, %v; want only #805 pending", out, err)
		}
		if got := matchNumbers(in.Rank(draft.Text, 0)); !slices.Equal(got, []int{805, 529}) {
			t.Fatalf("reported matches = %v; want [805 529]", got)
		}
		cfg := intakeConfig
		cfg.MatchFloor = 0.25
		if got := matchNumbers(NewIntake(cfg, snapshot).Rank(draft.Text, 0)); !slices.Equal(got, []int{805}) {
			t.Fatalf("matches with higher reporting floor = %v; want [805]", got)
		}
		if got := matchNumbers(in.Rank(draft.Text, 1)); !slices.Equal(got, []int{805}) {
			t.Fatalf("limited matches = %v; want [805]", got)
		}

		cfg.StrongFloor = 0.95
		out, err = NewIntake(cfg, snapshot).Decide(draft, nil)
		if err != nil || !out.File || len(out.Pending) != 0 {
			t.Fatalf("decision with higher strong floor = %+v, %v; want File", out, err)
		}
	})

	t.Run("identical family member", func(t *testing.T) {
		sibling := fixtureIssue(t, full, 664)
		draft := Draft{Text: sibling.Text, Kind: "task", Parent: sibling.Parent}
		// The pinned snapshot predates this target's section requirement.
		// Give both saved issues and the draft the same valid body.
		draft.Body += criteria
		family := slices.Clone(full)
		for i := range family {
			if family[i].Number == 663 || family[i].Number == 664 {
				family[i].Body += criteria
			}
		}

		out, err := NewIntake(intakeConfig, family).Decide(draft, nil)
		if err != nil || out.Use != 663 || out.File {
			t.Fatalf("decision = %+v, %v; want Use #663", out, err)
		}
	})

	t.Run("strongest decided duplicate", func(t *testing.T) {
		// The saved #862 lacks criteria, so it makes a strong match rather than
		// an identical one. The weaker #805 decision comes first.
		decisions := []Decision{{Number: 805, Choice: ChoiceDuplicate}, {Number: 862, Choice: ChoiceDuplicate}}
		out, err := NewIntake(intakeConfig, full).Decide(draft, decisions)
		if err != nil || out.Use != 862 || out.File {
			t.Fatalf("decision = %+v, %v; want Use #862", out, err)
		}
	})

	t.Run("distinct", func(t *testing.T) {
		decision := Decision{Number: 805, Choice: ChoiceDistinct, Reason: "Keep the lookup result for diagnosis."}
		out, err := in.Decide(draft, []Decision{decision})
		if err != nil || !out.File || !slices.Equal(out.Reasons, []Decision{decision}) {
			t.Fatalf("decision = %+v, %v; want File with distinct reason", out, err)
		}
	})

	t.Run("below reporting floor", func(t *testing.T) {
		draft := Draft{
			Text: Text{Title: "Desktop icon alignment", Body: "Space the toolbar glyphs evenly on small displays." + criteria},
			Kind: "task",
		}
		out, err := in.Decide(draft, nil)
		if err != nil || !out.File || len(in.Rank(draft.Text, 0)) != 0 {
			t.Fatalf("decision = %+v, %v; want File without reportable matches", out, err)
		}
	})
}

func TestIssueIntakeRejectsInvalidDecisions(t *testing.T) {
	snapshot := intakeFixture(t)
	lease := Draft{Text: fixtureIssue(t, snapshot, 862).Text, Kind: "task"}
	lease.Body += criteria
	snapshot = slices.DeleteFunc(snapshot, func(issue Issue) bool { return issue.Number == 862 })
	bug := recurrenceDraft()
	nonDefect := bug
	nonDefect.Defect = false
	in := NewIntake(intakeConfig, snapshot)

	for _, tc := range []struct {
		name     string
		draft    Draft
		decision Decision
		repeated bool
		wantRule string
	}{
		{name: "weak", draft: lease, decision: Decision{Number: 529, Choice: ChoiceDuplicate}, wantRule: "strong match"},
		{name: "closed duplicate", draft: bug, decision: Decision{Number: 994, Choice: ChoiceDuplicate}, wantRule: "open issue"},
		{name: "recurrence for a non-defect draft", draft: nonDefect, decision: Decision{Number: 994, Choice: ChoiceRecurrence}, wantRule: "both issues to be bugs"},
		{name: "distinct without reason", draft: lease, decision: Decision{Number: 805, Choice: ChoiceDistinct}, wantRule: "requires a reason"},
		{name: "unrelated without reason", draft: bug, decision: Decision{Number: 994, Choice: ChoiceUnrelated, Reason: " "}, wantRule: "requires a reason"},
		{name: "unknown choice", draft: lease, decision: Decision{Number: 805, Choice: "supersede"}, wantRule: "unknown decision"},
		{name: "repeated decision", draft: lease, decision: Decision{Number: 805, Choice: ChoiceDuplicate}, repeated: true, wantRule: "more than one decision"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decisions := []Decision{tc.decision}
			if tc.repeated {
				decisions = append(decisions, tc.decision)
			}
			_, err := in.Decide(tc.draft, decisions)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("#%d", tc.decision.Number)) ||
				!strings.Contains(err.Error(), tc.wantRule) {
				t.Fatalf("decision error = %v; want issue #%d and %q", err, tc.decision.Number, tc.wantRule)
			}
		})
	}
}

func TestIssueIntakeClosedOrigin(t *testing.T) {
	draft := Draft{Text: Text{Title: "Keep the diagnostic", Body: "Record the last failure." + criteria}, Kind: "task", For: 618}
	for _, origin := range []int{0, 618, 619} {
		in := NewIntake(intakeConfig, []Issue{{Text: draft.Text, Number: 805, Closed: true, For: origin}})
		matches := in.Rank(draft.Text, 0)
		out, err := in.Decide(draft, nil)
		if err != nil {
			t.Fatal(err)
		}

		if origin == 0 && len(matches) != 0 {
			t.Fatalf("scored a closed non-bug with no origin: %+v", matches)
		}
		if origin == draft.For {
			if out.File || !strings.Contains(out.Refused, "#805") {
				t.Fatalf("decision for same origin = %+v; want refusal naming #805", out)
			}
		} else if !out.File {
			t.Fatalf("decision for origin %d = %+v; want File", origin, out)
		}
	}
}

// Copied from katl-dev/katl cmd/katl-queue/issueintake_test.go at bd9e9acf.
func TestIssueIntakeInputs(t *testing.T) {
	in := NewIntake(intakeConfig, nil)
	for _, tc := range []struct {
		name, kind, body, wantRefusal string
	}{
		{"unknown kind", "enhancement", criteria, "enhancement"},
		{"empty kind", "", criteria, "unknown issue kind"},
		{"design kind", "design", "## Acceptance criteria\n- Verify.", ""},
		{"spike kind", "spike", "## Acceptance criteria\n- Verify.", ""},
		{"epic kind", "epic", "## Acceptance criteria\n- Verify.", ""},
		{"missing section", "task", "Issue without criteria", "Acceptance criteria"},
		{"empty section", "task", "## Acceptance criteria\n\n## Design\n- build", "Acceptance criteria"},
		{"fenced heading", "task", "```markdown\n## Acceptance criteria\n- example\n```", "Acceptance criteria"},
		{"backtick in fence info", "task", "```a`b\n## Acceptance criteria\n- x", ""},
		{"fenced content", "task", "## Acceptance criteria\n~~~\n- example\n~~~", "Acceptance criteria"},
		{"heading with closing hashes", "task", "## acceptance criteria ##\n- Verify the behavior.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := in.Decide(Draft{Text: Text{Title: "Issue", Body: tc.body}, Kind: tc.kind}, nil)
			if err != nil || out.File != (tc.wantRefusal == "") || !strings.Contains(out.Refused, tc.wantRefusal) {
				t.Fatalf("decision = %+v, %v; want refusal containing %q", out, err, tc.wantRefusal)
			}
		})
	}

	cfg := intakeConfig
	cfg.RequiredSection = "Done when"
	in = NewIntake(cfg, nil)
	for _, body := range []string{"**Done when:** The check passes.", "**Done when:**\n\n- The check passes.", "## Done when\n\n- The check passes."} {
		if !HasSection(body, "Done when") {
			t.Fatalf("section not found in %q", body)
		}
		out, err := in.Decide(Draft{Text: Text{Title: "Issue", Body: body}, Kind: "task", Defect: true}, nil)
		if err != nil || !out.File {
			t.Fatalf("decision for %q = %+v, %v; want File", body, out, err)
		}
	}
}

// Reject a reader that ignores headings, reads past a section boundary, or
// counts fenced examples as acceptance criteria.
func TestSection(t *testing.T) {
	for _, tc := range []struct {
		name, body, text string
		ok               bool
	}{
		{"heading", "Intro\n\n## Done when\n\n- a\n\n## Notes\nb", "\n\n- a", true},
		{"heading case and hashes", "### done WHEN ###\n- a", "\n- a", true},
		{"bold design boundary", "**Done when:** a\n**Design:** d", " a", true},
		{"other label boundary", "  **Done when:**  a  \n  **Notes:** b", "  a", true},
		{"empty before design", "**Done when:**\n**Design:** d", "", false},
		{"repeat marker", "**Done when:**\n**Done when:** a\n**Design:** d", "\n**Done when:** a", true},
		{"empty repeat marker", "**Done when:**\n**Done when:**", "\n**Done when:**", false},
		{"fenced only", "**Done when:**\n```\n## Notes\n- a\n```", "\n```\n## Notes\n- a\n```", false},
		{"fenced boundaries", "## Done when\n~~~\n**Design:** d\n## Notes\n~~~\n  - a\n**Other:** b", "\n~~~\n**Design:** d\n## Notes\n~~~\n  - a", true},
		{"fenced marker", "```\n**Done when:** a\n```", "", false},
		{"indented fence-like line", "    ```\n**Done when:** a", " a", true},
		{"nested fence with a heading-like comment", "**Done when:**\n- a\n  - run\n    ```sh\n    # build\n    make\n    ```\n- b\n", "\n- a\n  - run\n    ```sh\n    # build\n    make\n    ```\n- b", true},
		{"list markers only", "**Done when:**\n-\n1.\n+", "\n-\n1.\n+", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, ok := Section(tc.body, "Done when")
			if text != tc.text || ok != tc.ok {
				t.Errorf("Section = (%q, %t), want (%q, %t)", text, ok, tc.text, tc.ok)
			}
			if got := HasSection(tc.body, "Done when"); got != tc.ok {
				t.Errorf("HasSection = %t, want %t", got, tc.ok)
			}
		})
	}
}

func recurrenceDraft() Draft {
	return Draft{
		Text: Text{
			Title: "bootstrap: resolve GitHub repository identity once",
			Body:  "Bootstrap resolves repository identity independently. A fixed repository and a remote lookup disagree outside the checkout. Bind one repository once and reuse the selection for every request." + criteria,
		},
		Kind:   "task",
		Defect: true,
	}
}

// Copied from katl-dev/katl cmd/katl-queue/issueintake_test.go at bd9e9acf.
func TestIssueRecurrenceAudit(t *testing.T) {
	snapshot := intakeFixture(t)
	draft := recurrenceDraft()
	in := NewIntake(intakeConfig, snapshot)
	out, err := in.Decide(draft, nil)
	if err != nil || out.File || !slices.Equal(matchNumbers(out.Pending), []int{994, 995}) {
		t.Fatalf("decision = %+v, %v; want #994 and #995 pending", out, err)
	}

	first := Decision{Number: 994, Choice: ChoiceRecurrence}
	second := Decision{Number: 995, Choice: ChoiceRecurrence}
	out, err = in.Decide(draft, []Decision{second, first})
	if err != nil || !out.File || out.Audit == nil || out.Audit.Number != 0 ||
		!slices.Equal(out.Audit.Earlier, []int{994, 995}) || !slices.Equal(out.Reasons, []Decision{first, second}) {
		t.Fatalf("decision = %+v, audit %+v, error %v; want new audit for [994 995]", out, out.Audit, err)
	}

	out, err = in.Decide(draft, []Decision{first, {Number: 995, Choice: ChoiceUnrelated, Reason: "A separate configuration picks that remote."}})
	if err != nil || !out.File || out.Audit != nil {
		t.Fatalf("decision with one recurrence = %+v, %v; want File without an audit", out, err)
	}

	snapshot = append(snapshot,
		Issue{Number: 1000, Text: draft.Text, Bug: true},
		Issue{
			Number: 1001,
			Text:   Text{Title: "audit: two owners of GitHub repository identity", Body: "## Acceptance criteria\n- Verify ownership."},
			Audits: []int{994, 995},
		},
	)
	draft.Title = "publisher: bind repository identity for dependency lookups"
	out, err = NewIntake(intakeConfig, snapshot).Decide(draft, []Decision{first, second, {Number: 1000, Choice: ChoiceRecurrence}})
	if err != nil || !out.File || out.Audit == nil || out.Audit.Number != 1001 ||
		!slices.Equal(out.Audit.Earlier, []int{994, 995, 1000}) {
		t.Fatalf("decision = %+v, audit %+v, error %v; want to join #1001 for [994 995 1000]", out, out.Audit, err)
	}
}

// Copied from katl-dev/katl cmd/katl-queue/issueintake_test.go at bd9e9acf.
func TestIssueRecurrenceRefusesClosedAudit(t *testing.T) {
	snapshot := append(intakeFixture(t), Issue{
		Number: 1001,
		Closed: true,
		Text:   Text{Title: "audit: two owners of GitHub repository identity", Body: "## Acceptance criteria\n- Verify ownership."},
		Audits: []int{994, 995},
	})
	draft := recurrenceDraft()
	decisions := []Decision{{Number: 994, Choice: ChoiceRecurrence}, {Number: 995, Choice: ChoiceRecurrence}}

	out, err := NewIntake(intakeConfig, snapshot).Decide(draft, decisions)
	if err != nil || out.File || out.Refused != "recurrence audit #1001 is closed; reopen it" {
		t.Fatalf("decision = %+v, %v; want refusal to join closed audit #1001", out, err)
	}

	snapshot = append(snapshot, Issue{Number: 999, Closed: true, Audits: []int{994}})
	out, err = NewIntake(intakeConfig, snapshot).Decide(draft, decisions)
	if err != nil || out.File || out.Refused != "multiple audits already cover the failure class (#999, #1001); reconcile them" {
		t.Fatalf("decision = %+v, %v; want refusal naming both audits", out, err)
	}
}

// Copied from katl-dev/katl cmd/katl-queue/issueintake_test.go at bd9e9acf.
func TestIssueFamilyDoesNotTriggerRecurrence(t *testing.T) {
	snapshot := intakeFixture(t)
	draft := Draft{Text: fixtureIssue(t, snapshot, 994).Text, Kind: "task", Defect: true, Parent: 618}
	draft.Body += criteria
	for i := range snapshot {
		if snapshot[i].Number == 994 || snapshot[i].Number == 995 {
			snapshot[i].Parent = 618
		}
	}

	out, err := NewIntake(intakeConfig, snapshot).Decide(draft, nil)
	if err != nil || !out.File || len(out.Pending) != 0 {
		t.Fatalf("decision = %+v, %v; want File without family matches", out, err)
	}
}

// Copied from katl-dev/katl cmd/katl-queue/issueintake_test.go at bd9e9acf.
func TestIssueUnrelated(t *testing.T) {
	in := NewIntake(intakeConfig, intakeFixture(t))
	const reason = "The incorrect remote is selected by the bootstrap configuration."
	decisions := []Decision{{Number: 994, Choice: ChoiceUnrelated, Reason: reason}, {Number: 995, Choice: ChoiceUnrelated, Reason: reason}}

	out, err := in.Decide(recurrenceDraft(), decisions)
	if err != nil || !out.File || out.Audit != nil || !slices.Equal(out.Reasons, decisions) {
		t.Fatalf("decision = %+v, %v; want File with both unrelated reasons and no audit", out, err)
	}
}

func TestIssueIntakeDefault(t *testing.T) {
	snapshot := intakeFixture(t)
	draft := Draft{Text: fixtureIssue(t, snapshot, 862).Text, Kind: "task"}
	draft.Body += criteria
	in := NewIntake(intakeConfig, snapshot)

	out, err := in.Decide(draft, in.Default(draft))
	if err != nil || out.Use != 862 || out.File {
		t.Fatalf("default decision = %+v, %v; want Use of strongest open match #862", out, err)
	}

	draft = recurrenceDraft()
	out, err = in.Decide(draft, in.Default(draft))
	want := []Decision{{Number: 994, Choice: ChoiceRecurrence}, {Number: 995, Choice: ChoiceRecurrence}}
	if err != nil || !out.File || !slices.Equal(out.Reasons, want) {
		t.Fatalf("default bug decision = %+v, %v; want File with recurrence for both closed bugs", out, err)
	}

	// The defect flag, not the kind, makes closed bugs relevant to a draft.
	draft.Defect = false
	if got := in.Default(draft); len(got) != 0 {
		t.Fatalf("default decision for a non-defect draft = %+v; want none", got)
	}
	out, err = in.Decide(draft, []Decision{{Number: 994, Choice: ChoiceRecurrence}})
	if err == nil || !strings.Contains(err.Error(), "both issues to be bugs") {
		t.Fatalf("recurrence for a non-defect draft = %+v, %v; want a refusal", out, err)
	}
	if out, err = in.Decide(draft, nil); err != nil || !out.File || len(out.Pending) != 0 {
		t.Fatalf("non-defect draft = %+v, %v; want File without pending closed bugs", out, err)
	}
}
