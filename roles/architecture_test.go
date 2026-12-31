package roles

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

// Shape-only validation would accept invented keys, unsupported coverage
// and citations that repeat the same change under different identifiers.
func TestArchitectureSpreadAnswers(t *testing.T) {
	template := loadRole(t, ArchitectureRole)
	if template.Access != agent.ReadOnly || template.Web || template.AllowsRequests() {
		t.Fatal("architecture review was given authoring access")
	}
	var schema struct {
		Properties map[string]json.RawMessage
	}
	if err := json.Unmarshal(template.Schema(), &schema); err != nil {
		t.Fatal(err)
	}
	items := readSchema(t, schema.Properties["spread_answers"]).Items
	shared := readSchema(t, []byte(SpreadAnswersSchema)).Items
	if string(items) != string(schemaJSON(shared)) {
		t.Fatal("the template does not use the shared spread answer declaration")
	}
	head := &ArchitectureContext{Candidates: []SpreadEvidence{
		{ID: "parser", Sites: map[string]string{"1": "parse.go", "2": "reader.go"}, Matches: map[int]bool{23: true}},
		{ID: "codec", Sites: map[string]string{"1": "encode.go", "2": "decode.go"}, Matches: map[int]bool{23: true}},
	}}
	window := &ArchitectureContext{
		Window: true,
		Candidates: []SpreadEvidence{{
			ID:      "parser",
			Measure: SpreadCoupledUnits,
			Sites:   map[string]string{"1": "first", "2": "second"},
			WindowSites: map[string]SpreadEvidenceSite{
				"1.1": {Commit: "first", Path: "parse.go", File: "parse.go", Side: SpreadFirstSide},
				"1.2": {Commit: "first", Path: "reader.go", File: "reader.go", Side: SpreadSecondSide},
				"2.1": {Commit: "second", Path: "reader.go", File: "reader.go", Side: SpreadSecondSide},
			},
		}},
	}
	correction := SpreadCorrection{
		Title:          "Share the parser default",
		Kind:           "task",
		Change:         "Move the default into the parser.",
		Acceptance:     "Both callers still accept an empty value.",
		Planning:       "direct",
		PlanningReason: "The callers and edits are specified.",
	}
	for _, tc := range []struct {
		name, problem string
		window        bool
		change        func(*SpreadAnswer)
	}{
		{name: "grouped correction"},
		{
			name: "one-time rename",
			change: func(a *SpreadAnswer) {
				a.Decision, a.Reason, a.Correction = "leave", "This was a one-time rename.", nil
				a.Candidates[0].Evidence, a.Candidates[1].Evidence = []string{"1"}, []string{"1"}
			},
		},
		{name: "invented key", problem: "unknown or repeated candidate", change: func(a *SpreadAnswer) { a.Candidates[1].Candidate = "new" }},
		{name: "omitted candidate", problem: "missing decision for codec", change: func(a *SpreadAnswer) { a.Candidates = a.Candidates[:1] }},
		{name: "offered coverage", change: func(a *SpreadAnswer) { n := 23; a.CoveredBy, a.Correction = &n, nil }},
		{name: "unsupported coverage", problem: "offered open match", change: func(a *SpreadAnswer) { n := 24; a.CoveredBy, a.Correction = &n, nil }},
		{name: "repeated citation", problem: "repeated evidence", change: func(a *SpreadAnswer) { a.Candidates[0].Evidence[1] = "1" }},
		{name: "window correction", window: true},
		{
			name:    "single-change window correction",
			window:  true,
			problem: "two distinct changes",
			change: func(a *SpreadAnswer) {
				a.Candidates[0].Evidence[1] = "1.2"
			},
		},
		{name: "invalid planning choice", problem: "task planning must be", change: func(a *SpreadAnswer) { a.Correction.Planning = "" }},
		{name: "spread consolidation", problem: "decision must be leave or issue", change: func(a *SpreadAnswer) { a.Decision = "consolidate" }},
		{name: "oversized draft", problem: "rendered correction exceeds", change: func(a *SpreadAnswer) { a.Cost = strings.Repeat("x", 4000) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := correction
			answer := SpreadAnswer{
				Decision:   "issue",
				Reason:     "Both callers choose the same fallback.",
				Obligation: "Choose an empty-input fallback.",
				NextEdit:   "A new default would require changes to both callers.",
				Cost:       "Use the current dependency.",
				Correction: &c,
			}
			ctx := head
			fields := map[string]any{}
			if tc.window {
				ctx = window
				fields["status"], fields["summary"], fields["instances"] = "done", nil, nil
				answer.Candidates = []SpreadCitation{{Candidate: "parser", Evidence: []string{"1.1", "2.1"}}}
			} else {
				answer.Candidates = []SpreadCitation{
					{Candidate: "parser", Evidence: []string{"1", "2"}},
					{Candidate: "codec", Evidence: []string{"1", "2"}},
				}
			}
			if tc.change != nil {
				tc.change(&answer)
			}
			fields["spread_answers"] = []SpreadAnswer{answer}
			err := template.Validate([]byte(rolestest.Architecture(fields)), Context{Architecture: ctx, RequiredSection: "Acceptance"})
			if tc.problem == "" && err != nil || tc.problem != "" && (err == nil || !strings.Contains(err.Error(), tc.problem)) {
				t.Fatalf("validation = %v, want %q", err, tc.problem)
			}
		})
	}
}
