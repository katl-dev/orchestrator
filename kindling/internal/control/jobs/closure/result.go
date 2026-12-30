package closure

import (
	"encoding/json"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
)

// schema is the schema of a closure assessment.
var schema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object", "additionalProperties": false,
  "required": ["verdict", "reason", "account", "replacements", "drafts"],
  "properties": {
    "verdict": {"type": "string", "enum": ["close", "stands", "unsure"]},
    "reason": {"type": "string"},
    "account": {"type": "array", "items": {
      "type": "object", "additionalProperties": false,
      "required": ["quote", "disposition", "evidence", "issue", "draft"],
      "properties": {
        "quote": {"type": "string"},
        "disposition": {"type": "string", "enum": ["met", "dropped", "moved", "draft"]},
        "evidence": {"type": "string"},
        "issue": {"type": "integer"},
        "draft": {"type": "string"}
      }
    }},
    "replacements": {"type": "array", "items": {
      "type": "object", "additionalProperties": false,
      "required": ["issue", "revision", "body"],
      "properties": {
        "issue": {"type": "integer"},
        "revision": {"type": "string"},
        "body": {"type": "string"}
      }
    }},
    "drafts": {"type": "array", "items": DRAFT_ITEM}
  }
}`, "DRAFT_ITEM", answers.DraftItem(`"task", "design", "spike", "epic"`)))
