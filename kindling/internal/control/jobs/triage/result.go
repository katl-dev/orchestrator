package triage

import (
	"encoding/json"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// Schema is the schema of the triager's result.
//
// Deliberate duplication: diagnose.Schema states the fields that its
// actions share with these. See there for when to join them.
var Schema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["action", "reason", "issue", "title", "body", "blocked_by", "release_dependants", "defect", "guidance", "replacement_body", "pr_disposition", "evidence", "kindling_change", "summary", "why", "do", "category", "moved_outcome", "narrowing"],
  "properties": {
    "action": {"type": "string", "enum": ["retry", "existing", "task", "design", "maintainer", "change", "redo", "split", "close_issue"]},
    "reason": {"type": "string"},
    "summary": {"type": "string"},
    "why": {"type": "string"},
    "do": {"type": "string"},
    "category": {"type": "string", "enum": [STATEMENT_CATEGORIES]},
    "evidence": {"type": "string"},
    "issue": {"type": "integer", "description": "Set to 0."},
    "title": {"type": "string"},
    "body": {"type": "string"},
    "blocked_by": {"type": "array", "items": {"type": "integer"}, "description": "All open prerequisites of the source issue for existing, or of the filed issue for task, design or split. Use an empty list for other actions."},
    "release_dependants": {"type": "array", "items": {"type": "integer"}, "description": "For split, the open dependants of the source that need only the filed part. For existing, those whose need has already merged. Use an empty list for other actions."},
    "defect": {"type": "string", "enum": ["none", "merged", "fails_check"]},
    "guidance": {"type": "string"},
    "replacement_body": {"type": "string"},
    "moved_outcome": {"type": ["string", "null"]},
    "narrowing": {
      "type": ["object", "null"],
      "additionalProperties": false,
      "required": ["obligation", "finding", "exclusion", "reason", "remaining", "requirement"],
      "properties": {
        "obligation": {"type": "string"},
        "finding": {"type": "string"},
        "exclusion": {"type": "string"},
        "reason": {"type": "string"},
        "remaining": {"type": "string"},
        "requirement": {"type": "string"}
      }
    },
    "pr_disposition": {"type": "string", "enum": ["", "keep", "close"]},
    "kindling_change": {"type": "boolean"}
  }
}`, "STATEMENT_CATEGORIES", `"", "`+strings.Join(issue.StatementCategories, `", "`)+`"`))
