package answers

import (
	"encoding/json"
	"fmt"

	"github.com/katl-dev/orchestrator/roles"
)

type accountProperty struct {
	name   string
	schema json.RawMessage
}

// accountProperties are the result properties of roles.AuthorOwnership, in the
// order results show them. A plan carries the first two.
var accountProperties = []accountProperty{
	{"change", json.RawMessage(`{"type": ["string", "null"], "enum": ["mechanical", "behaviour", null], "description": "Whether the whole change is mechanical or changes behaviour. Null for an outcome or job without an account."}`)},
	{
		"owners",
		json.RawMessage(`{"type": ["array", "null"], "description": "One row per decision for behaviour, empty for mechanical, null without an account.", "items": {
  "type": "object", "additionalProperties": false, "required": ["question", "owner", "route", "agree", "varies"],
  "properties": {"question": {"type": "string"}, "owner": {"type": "string"}, "route": {"type": "string"}, "agree": {"type": "string"}, "varies": {"type": "string"}}
}}`),
	},
	{
		"repairs",
		json.RawMessage(`{"type": ["array", "null"], "description": "Every completed and deferred repair in the whole change, empty when there is none, null without an account.", "items": ` + OwnershipRepairSchema + `}`),
	},
}

// OwnershipRepairSchema is the repair object shared by authors and reviewers.
var OwnershipRepairSchema = fmt.Sprintf(`{
  "type": "object", "additionalProperties": false, "required": ["question", "owner_path", "definition", "retire", "callers", "preserve", "compatibility"],
  "properties": {
    "question": {"type": "string"}, "owner_path": {"type": "string"}, "definition": {"type": "string"},
    "retire": {"type": "array", "minItems": 1, "maxItems": %d, "items": {"type": "object", "additionalProperties": false, "required": ["path", "literal"], "properties": {"path": {"type": "string"}, "literal": {"type": "string"}}}},
    "callers": {"type": "array", "minItems": 1, "maxItems": %d, "items": {"type": "object", "additionalProperties": false, "required": ["path", "name"], "properties": {"path": {"type": "string"}, "name": {"type": "string"}}}},
    "preserve": {"type": "string"}, "compatibility": {"type": "string"}
  }
}`, roles.MaxOwnershipRetirements, roles.MaxOwnershipRepairCallers)

func withAccount(schema json.RawMessage, properties []accountProperty) (json.RawMessage, error) {
	for _, p := range properties {
		var err error
		if schema, err = AddRequiredProperty(schema, p.name, p.schema); err != nil {
			return nil, err
		}
	}
	return schema, nil
}

// MustOwnershipSchema extends a schema written in this package.
func MustOwnershipSchema(schema json.RawMessage, author bool) json.RawMessage {
	extended, err := WithOwnership(schema, author)
	if err != nil {
		panic(err)
	}
	return extended
}

// WithOwnership extends a result with the planner or author fields.
func WithOwnership(schema json.RawMessage, author bool) (json.RawMessage, error) {
	properties := accountProperties[:2]
	if author {
		properties = accountProperties
	}
	return withAccount(schema, properties)
}

// SplitOwnership reads the author fields and leaves the underlying role result.
func SplitOwnership(raw json.RawMessage) (roles.AuthorOwnership, json.RawMessage, []string) {
	var a roles.AuthorOwnership
	for i, dst := range []any{&a.Change, &a.Owners, &a.Repairs} {
		var problems []string
		if raw, problems = SplitProperty(raw, accountProperties[i].name, dst); len(problems) > 0 {
			return a, nil, problems
		}
	}
	return a, raw, nil
}
