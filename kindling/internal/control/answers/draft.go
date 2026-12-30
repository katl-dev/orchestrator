package answers

import "strings"

// draftItemSchema is the schema of one draft, shared by every result that
// carries drafts so that they cannot drift.
const draftItemSchema = `{
          "type": "object",
          "additionalProperties": false,
          "required": ["key", "title", "body", "kind", "areas", "parent", "parent_draft", "after", "blocked_by", "blocks", "kindling_change"],
          "properties": {
            "key": {"type": "string"},
            "title": {"type": "string"},
            "body": {"type": "string"},
            "kind": {"type": "string", "enum": [KINDS]},
            "areas": {"type": "array", "items": {"type": "string"}},
            "parent": {"type": "integer"},
            "parent_draft": {"type": "integer"},
            "after": {"type": "array", "items": {"type": "integer"}},
            "blocked_by": {"type": "array", "items": {"type": "integer"}},
            "blocks": {"type": "array", "items": {"type": "integer"}},
            "kindling_change": {"type": "boolean"}
          }
        }`

// DraftItem is the schema of one draft with the kinds it may have.
func DraftItem(kinds string) string {
	return strings.ReplaceAll(draftItemSchema, "KINDS", kinds)
}
