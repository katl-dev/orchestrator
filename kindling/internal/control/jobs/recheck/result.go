package recheck

import "encoding/json"

// Schema is the schema of the rechecker's result.
var Schema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["verdict", "summary"],
  "properties": {
    "verdict": {"type": "string", "enum": ["holds", "stale"]},
    "summary": {"type": "string"}
  }
}`)

type verdict struct {
	Verdict string `json:"verdict"`
	Summary string `json:"summary"`
}
