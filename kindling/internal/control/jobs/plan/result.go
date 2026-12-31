package plan

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/roles"
)

// Schema is the schema of the planner's result.
var Schema = answers.MustOwnershipSchema(json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "plan", "need", "met", "excluded_outcome"],
  "properties": {
    "status": {"type": "string", "enum": ["plan", "stopped", "met"]},
    "plan": {"type": "string"},
    "excluded_outcome": {"type": ["string", "null"]},
    MET_PROPERTY,
    "need": `+answers.NeedSchema+`
  }
}`, "MET_PROPERTY", metProperty)), false)

const metProperty = `"met": {"type": "object", "additionalProperties": false, "required": ["account", "refs"], "properties": {"account": {"type": "string"}, "refs": {"type": "array", "items": {"type": "string"}}}}`

// Result is the planner's structured reply.
type Result struct {
	roles.DecisionOwners
	ExcludedOutcome string          `json:"excluded_outcome"`
	Status          string          `json:"status"`
	Plan            string          `json:"plan"`
	Need            ledger.Need     `json:"need"`
	Met             author.MetClaim `json:"met"`
}

var (
	planHeading          = regexp.MustCompile(`^ {0,3}#{1,6}[ \t]+(.*?)(?:[ \t]+#+)?[ \t]*$`)
	planHeadingUnderline = regexp.MustCompile(`^ {0,3}(?:=+|-+)[ \t]*$`)
)

// planWithOwners appends the section rendered from the plan's owners, which the
// planner leaves out of its own text.
func planWithOwners(result Result) (string, []string) {
	section, err := result.PlanSection()
	if err != nil {
		return "", answers.Problems(err)
	}
	plan := strings.TrimRight(result.Plan, " \t\r\n")
	title := strings.TrimPrefix(roles.OwnersHeading, "## ")
	previousTitle := false
	for line := range field.MarkdownLines(plan) {
		if line.Fence != "" {
			previousTitle = false
			continue
		}
		text := strings.TrimRight(line.Text, "\r\n")
		heading := planHeading.FindStringSubmatch(text)
		if heading != nil && strings.Join(strings.Fields(heading[1]), " ") == title ||
			previousTitle && planHeadingUnderline.MatchString(text) {
			return "", []string{"plan: leave out the `" + roles.OwnersHeading + "` section, which Kindling renders from owners"}
		}
		trimmed := strings.TrimLeft(text, " ")
		previousTitle = len(text)-len(trimmed) <= 3 && !strings.HasPrefix(trimmed, "\t") &&
			strings.Join(strings.Fields(trimmed), " ") == title
	}
	if section == "" {
		return result.Plan, nil
	}
	if _, _, open := field.OpenFence(plan); open {
		return "", []string{"plan: close the code fence before Kindling appends the owners section"}
	}
	return plan + "\n\n" + section, nil
}
