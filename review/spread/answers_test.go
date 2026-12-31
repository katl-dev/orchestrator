package spread

import (
	"errors"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/roles"
)

// Reject treating a citation count as evidence of distinct sites, accepting
// overlapping groups, or letting a correction bypass the draft renderer.
func TestSpreadAnswerValidation(t *testing.T) {
	candidates := []Evidence{
		{ID: "a", Sites: map[string]string{"1": "path-a", "2": "path-a", "3": "path-b"}, Matches: map[int]bool{7: true}},
		{ID: "b", Sites: map[string]string{"1": "path-c", "2": "path-d"}, Matches: map[int]bool{7: true, 8: true}},
	}
	for _, tt := range []struct {
		name string
		edit func(*roles.SpreadAnswer)
		want string
	}{
		{"grouped issue", func(*roles.SpreadAnswer) {}, ""},
		{"duplicate path", func(a *roles.SpreadAnswer) { a.Candidates[0].Evidence = []string{"1", "2"} }, "two distinct sites"},
		{"unknown citation", func(a *roles.SpreadAnswer) { a.Candidates[0].Evidence = []string{"1", "4"} }, "unknown or repeated evidence"},
		{"missing answer", func(a *roles.SpreadAnswer) { a.Candidates = a.Candidates[:1] }, "missing decision for b"},
		{"overlapping group", func(a *roles.SpreadAnswer) { a.Candidates = append(a.Candidates, a.Candidates[0]) }, "unknown or repeated candidate"},
		{"unknown coverage", func(a *roles.SpreadAnswer) { n := 8; a.CoveredBy = &n; a.Correction = nil }, "offered open match"},
		{"valid coverage", func(a *roles.SpreadAnswer) { n := 7; a.CoveredBy = &n; a.Correction = nil }, ""},
		{"wrong decision", func(a *roles.SpreadAnswer) { a.Decision = "consolidate" }, "leave or issue"},
		{"no correction", func(a *roles.SpreadAnswer) { a.Correction = nil }, "exactly one"},
		{"direct without reason", func(a *roles.SpreadAnswer) { a.Correction.Planning = "direct" }, "planning_reason"},
		{"design with planning", func(a *roles.SpreadAnswer) { a.Correction.Kind = "design" }, "design has no planning choice"},
		{"unrenderable draft", func(a *roles.SpreadAnswer) { a.Correction.Change = "too long after rendering" }, "rendered draft exceeds limit"},
		{"valid leave", func(a *roles.SpreadAnswer) { a.Decision = "leave"; a.Correction = nil }, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := roles.SpreadAnswer{
				Candidates: []roles.SpreadCitation{
					{Candidate: "a", Evidence: []string{"1", "3"}},
					{Candidate: "b", Evidence: []string{"1", "2"}},
				},
				Decision:   "issue",
				Reason:     "All callers derive the same value.",
				Obligation: "Derive value",
				NextEdit:   "Change the derivation.",
				Cost:       "One function is cheaper than four edits.",
				Correction: &roles.SpreadCorrection{
					Title:      "Share derivation",
					Kind:       "task",
					Change:     "Extract the shared decision.",
					Acceptance: "Both callers agree.",
					Planning:   "plan",
				},
			}
			tt.edit(&a)
			got := ValidateAnswers(candidates, []roles.SpreadAnswer{a}, func(answer roles.SpreadAnswer) error {
				if answer.Correction.Change == "too long after rendering" {
					return errors.New("rendered draft exceeds limit")
				}
				return nil
			})
			if tt.want == "" && len(got) != 0 || tt.want != "" && !strings.Contains(strings.Join(got, "\n"), tt.want) {
				t.Fatalf("validation = %v, want %q", got, tt.want)
			}
		})
	}
}
