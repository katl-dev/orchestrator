package review

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// ruleResult is one finding the finder reports, in its template's shape.
func ruleResult(t *testing.T) string {
	t.Helper()
	raw, err := json.Marshal(templateReview{
		Summary: "s",
		Findings: []templateFinding{{
			At:          ledger.Location{Path: "a.go", Line: 9},
			Question:    reviewpolicy.Rule,
			Origin:      reviewpolicy.Change,
			Trigger:     reviewpolicy.Ordinary,
			Consequence: reviewpolicy.WrongResult,
			Effect:      "It breaks a rule.",
			OnMain:      "The prior behaviour holds.",
			Elsewhere:   []ledger.Location{},
			Evidence:    "The cited line shows it.",
			Title:       "Address the finding",
			DoneWhen:    "The cited case works.",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Losing the diff must not cap a verified block.
func TestLaterRoundWithoutADiffCapsNothing(t *testing.T) {
	earlier := &issue.Review{}
	// A rule finding on main is a follow-up in any round, so this one is about Done-when.
	raw := strings.Replace(ruleResult(t), `"question":"rule"`, `"question":"done_when"`, 1)
	result, problems := decodeReviewer(loadTemplate(t, "reviewer"), []byte(raw), reviewContext(earlier))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	c := reviewContext(earlier)
	c.Elsewhere = append(c.Elsewhere, nil)
	checked := `{"checks":[{"finding":"1","holds":"yes","reason":"The code shows the behaviour.","origin":"main","trigger":"ordinary","consequence":"wrong_result","confirmed":[],"duplicate":null,"group":null}]}`
	checks, problems := decodeChecker(loadTemplate(t, "checker"), []byte(checked), c)
	if len(problems) > 0 {
		t.Fatal(problems)
	}

	empty := map[string]map[int]bool{}
	for _, tc := range []struct {
		name       string
		added, own map[string]map[int]bool
	}{
		{"earlier head diff unavailable", nil, empty},
		{"pull request diff unavailable", empty, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := judgeReview(result, checks, earlier, tc.added, tc.own, true, nil)
			if got.Verdict != ledger.OutcomeChanges || got.Findings[0].Disposition != reviewpolicy.Block || got.Findings[0].Capped {
				t.Errorf("judged %+v, want the block kept", got)
			}
		})
	}
}

// The finder may report facts only. Accepting severity would let it decide its own finding.
func TestDecodeReviewerRefusesSeverity(t *testing.T) {
	raw := strings.Replace(ruleResult(t), `"question":`, `"severity":"blocking","question":`, 1)
	_, problems := decodeReviewer(loadTemplate(t, "reviewer"), []byte(raw), reviewContext(nil))
	if !slices.ContainsFunc(problems, func(problem string) bool {
		return strings.Contains(problem, "findings[0].severity") && strings.Contains(problem, "unknown property")
	}) {
		t.Fatalf("severity refusal = %v", problems)
	}
}

func TestWithLowRiskRequiresTheField(t *testing.T) {
	raw, err := withLowRisk(loadTemplate(t, "reviewer").Schema())
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Required   []string
		Properties map[string]json.RawMessage
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	// Strict output needs every property to be required.
	if len(schema.Required) != len(schema.Properties) || schema.Properties[lowRiskField] == nil || schema.Properties["findings"] == nil {
		t.Errorf("required %q for %d properties", schema.Required, len(schema.Properties))
	}
}
