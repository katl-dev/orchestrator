package issues

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"
)

// Adapted from katl-dev/katl cmd/katl-queue/parents_test.go. The counts
// distinguish time of creation, closure and reopening at the UTC boundaries.
func TestParentsReport(t *testing.T) {
	raw, err := os.ReadFile("testdata/graph.json")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot GraphSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	slices.Reverse(snapshot.Issues)

	report, err := EvaluateGraph(snapshot, Labels{Design: []string{"design"}}, "Acceptance criteria", 3)
	if err != nil {
		t.Fatal(err)
	}
	for _, section := range []struct {
		name string
		got  []GraphFinding
		want []int
	}{
		{"all children closed", report.Finished, []int{1}},
		{"condition references resolved", report.ConditionsMet, []int{5}},
		{"stalled for seven days", report.Stalled, []int{3}},
		{"condition missing", report.MissingCondition, []int{1, 3, 7}},
	} {
		t.Run(section.name, func(t *testing.T) {
			var numbers []int
			for _, finding := range section.got {
				numbers = append(numbers, finding.Number)
			}
			if !slices.Equal(numbers, section.want) {
				t.Errorf("issues = %v, want %v", numbers, section.want)
			}
		})
	}
	if want := []GraphDay{
		{Date: "2026-01-13", IssueCounts: IssueCounts{Opened: 1, Closed: 1, Open: 12}},
		{Date: "2026-01-14", IssueCounts: IssueCounts{Closed: 2, Open: 10}},
		{Date: "2026-01-15", IssueCounts: IssueCounts{Open: 11}},
	}; !slices.Equal(report.Days, want) {
		t.Errorf("daily counts = %+v, want %+v", report.Days, want)
	}
	if want := []GraphMilestone{
		{Name: "", IssueCounts: IssueCounts{Closed: 1, Open: 10}},
		{Name: "Roadmap", IssueCounts: IssueCounts{Opened: 1, Closed: 2, Open: 1}},
	}; !slices.Equal(report.Milestones, want) {
		t.Errorf("milestone counts = %+v, want %+v", report.Milestones, want)
	}
}

// Follow-ups and Design lines both leave a task's closure to its own work.
func TestGraphTasksAreNotParentOrDesignCandidates(t *testing.T) {
	for _, tt := range []struct {
		name  string
		issue GraphIssue
	}{
		{"closed follow-ups", GraphIssue{
			Number: 1,
			SubIssues: []GraphSubIssue{
				{Closed: true, ChangedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
			},
		}},
		{"design line", GraphIssue{Number: 2, Body: "Design: docs/x.md"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			report := testGraph(t, []GraphIssue{tt.issue}, nil)
			if len(report.Finished)+len(report.ConditionsMet)+len(report.Stalled)+len(report.MissingCondition) != 0 {
				t.Fatalf("unexpected task findings: %+v", report)
			}
		})
	}
}

// A configured section supplies the condition only outside a fenced example.
func TestGraphRequiredSection(t *testing.T) {
	report := testGraph(t, []GraphIssue{
		{Number: 1, Labels: []string{"proposal"}, Body: "**Acceptance criteria:** A passing check"},
		{Number: 2, Labels: []string{"proposal"}, Body: "~~~markdown\n## Acceptance criteria\nA passing check\n~~~"},
	}, nil)
	if want := []GraphFinding{{Number: 2}}; !slices.Equal(report.MissingCondition, want) {
		t.Fatalf("missing condition = %+v, want %+v", report.MissingCondition, want)
	}
}

// Only the state of the referenced repository and number resolves a link.
func TestGraphConditionReferences(t *testing.T) {
	for _, tt := range []struct {
		name     string
		body     string
		resolved bool
	}{
		{"missing", "Closes when: #99 closes", false},
		{"same number in another repository", "Closes when: other/repo#2 closes", false},
		{"local number", "Closes when: #2 closes", true},
		{"qualified number", "Closes when: KATL-DEV/KATL#2 closes", true},
		{"local issue link", "Closes when: https://github.com/KATL-dev/katl/issues/2 closes", true},
		{"bold condition with external pull request", "**Closes when:** https://github.com/Other/Repo/pull/3 merges", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			report := testGraph(t, []GraphIssue{
				{Number: 1, Title: "Design", Labels: []string{"proposal"}, Body: tt.body},
				{Number: 2, Closed: true},
			}, []GraphReference{{Repository: "other/repo", Number: 3, Resolved: true}})
			var want []GraphFinding
			if tt.resolved {
				want = []GraphFinding{{Number: 1, Title: "Design"}}
			}
			if !slices.Equal(report.ConditionsMet, want) || len(report.MissingCondition) != 0 {
				t.Fatalf("conditions met = %+v, want %+v, missing = %+v", report.ConditionsMet, want, report.MissingCondition)
			}
		})
	}
}

// The same dependency links cease to form a cycle when a member closes.
func TestGraphCyclesUseOpenIssues(t *testing.T) {
	issues := []GraphIssue{
		{Number: 1, Blockers: []int{2}},
		{Number: 2, Blockers: []int{1}},
	}
	want := []Cycle[int]{{Members: []int{1, 2}, Edges: [][2]int{{1, 2}, {2, 1}}}}
	if got := testGraph(t, issues, nil).Cycles; !reflect.DeepEqual(got, want) {
		t.Fatalf("cycles = %+v, want %+v", got, want)
	}

	issues[1].Closed = true
	if got := testGraph(t, issues, nil).Cycles; len(got) != 0 {
		t.Fatalf("cycles with a closed issue = %+v, want none", got)
	}
}

func testGraph(t *testing.T, issues []GraphIssue, refs []GraphReference) GraphReport {
	t.Helper()
	report, err := EvaluateGraph(GraphSnapshot{
		At: time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC), Repository: "Katl-Dev/katl",
		Issues: issues, References: refs,
	}, Labels{Design: []string{"proposal"}}, "Acceptance criteria", 3)
	if err != nil {
		t.Fatal(err)
	}
	return report
}
