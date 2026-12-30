package plan

import (
	"encoding/json"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Schema is the schema of the planner's result.
var Schema = json.RawMessage(strings.ReplaceAll(`{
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
}`, "MET_PROPERTY", metProperty))

const metProperty = `"met": {"type": "object", "additionalProperties": false, "required": ["account", "refs"], "properties": {"account": {"type": "string"}, "refs": {"type": "array", "items": {"type": "string"}}}}`

// Deliberate duplication: plannerResult in control's builders_test.go encodes the
// same. Join them if this type is exported.
type result struct {
	ExcludedOutcome string          `json:"excluded_outcome"`
	Status          string          `json:"status"`
	Plan            string          `json:"plan"`
	Need            ledger.Need     `json:"need"`
	Met             author.MetClaim `json:"met"`
}
