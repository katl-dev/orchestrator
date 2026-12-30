package risk

import "encoding/json"

// Schema is the schema of the risk judge's result.
var Schema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["verdict", "category", "path", "reason"],
  "properties": {
    "verdict": {"type": "string", "enum": ["risky", "ordinary"]},
    "category": {"type": "string", "enum": ["", "disk", "update", "security", "trust", "recovery"]},
    "path": {"type": "string"},
    "reason": {"type": "string"}
  }
}`)

type verdict struct {
	Verdict  string `json:"verdict"`
	Category string `json:"category"`
	Path     string `json:"path"`
	Reason   string `json:"reason"`
}
