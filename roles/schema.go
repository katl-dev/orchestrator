package roles

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const (
	jsonString  = "string"
	jsonInteger = "integer"
	jsonObject  = "object"
	jsonArray   = "array"
	jsonNull    = "null"
)

var (
	locationFields = []Entry{{Name: "path", Type: jsonString}, {Name: "line", Type: jsonInteger}}
	commitFields   = []Entry{{Name: "subject", Type: jsonString}, {Name: "body", Type: jsonString}}
)

func (t *Template) fields(e Entry) []Entry {
	switch e.Type {
	case locationType:
		return locationFields
	case commitType:
		return commitFields
	default:
		return t.groups[e.Group]
	}
}

func (e Entry) kind() string {
	switch e.Type {
	case lineType, proseType, choiceType, jsonString:
		return jsonString
	case issueType, jsonInteger:
		return jsonInteger
	default:
		return jsonObject
	}
}

func (e Entry) nullable() bool {
	return e.Optional || e.When != nil
}

// Schema derives the strict structured-result schema from the declaration.
func (t *Template) Schema() json.RawMessage {
	return schemaJSON(t.objectSchema(t.Result))
}

// Files lists the output files declared by the result, in declaration order.
func (t *Template) Files() []Entry {
	var files []Entry
	seenGroups := make(map[string]bool)
	for _, entry := range t.Result {
		if entry.Type == fileType {
			files = append(files, entry)
		}
		if entry.Group == "" || seenGroups[entry.Group] {
			continue
		}
		seenGroups[entry.Group] = true
		for _, field := range t.groups[entry.Group] {
			if field.Type == fileType {
				files = append(files, field)
			}
		}
	}
	return files
}

func (t *Template) objectSchema(entries []Entry) map[string]any {
	var properties bytes.Buffer
	required := make([]string, 0, len(entries))
	properties.WriteByte('{')
	for _, entry := range entries {
		if entry.Type == fileType {
			continue
		}
		if len(required) != 0 {
			properties.WriteByte(',')
		}
		properties.Write(schemaJSON(entry.Name))
		properties.WriteByte(':')
		properties.Write(schemaJSON(t.entrySchema(entry)))
		required = append(required, entry.Name)
	}
	properties.WriteByte('}')
	return map[string]any{
		"type": jsonObject, "additionalProperties": false,
		"properties": json.RawMessage(properties.Bytes()), "required": required,
	}
}

func (t *Template) entrySchema(e Entry) map[string]any {
	kind := e.kind()
	schema := map[string]any{"type": kind}
	switch kind {
	case jsonObject:
		schema = t.objectSchema(t.fields(e))
	case jsonInteger:
		schema["minimum"] = 1
	}
	if e.Type == choiceType {
		enum := make([]any, 0, len(e.Values)+1)
		for _, value := range e.Values {
			enum = append(enum, value)
		}
		if e.List == 0 && e.nullable() {
			enum = append(enum, nil)
		}
		schema["enum"] = enum
	}

	if e.List > 0 {
		kind = jsonArray
		schema = map[string]any{
			"type": kind, "items": schema, "maxItems": e.List, "minItems": e.Min,
		}
	}
	if e.nullable() {
		if kind == jsonObject {
			schema = map[string]any{"anyOf": []any{schema, map[string]any{"type": jsonNull}}}
		} else {
			schema["type"] = []string{kind, jsonNull}
		}
	}
	if description := e.description(); description != "" {
		schema["description"] = description
	}
	return schema
}

func (e Entry) description() string {
	var rule string
	switch e.Type {
	case lineType:
		rule = fmt.Sprintf("One line of at most %d characters, with no control characters.", e.Cap())
	case proseType:
		rule = fmt.Sprintf("At most %d characters, with no control characters but newline and tab.", e.Cap())
	case commitType:
		cap := e.Cap()
		rule = fmt.Sprintf("A subject of at most %d characters and a body of at most %d,%03d.",
			fieldTypes[commitType].subjectCap, cap/1000, cap%1000)
	case issueType:
		rule = "The number of an issue or pull request of the repository."
	case locationType:
		rule = "A path relative to the repository root and a line in that file."
	}
	description := strings.TrimSpace(e.Doc + " " + rule)
	if len(e.When) == 0 {
		return description
	}

	var conditions []string
	for _, name := range slices.Sorted(maps.Keys(e.When)) {
		conditions = append(conditions, fmt.Sprintf("%s is one of %s", name, schemaJSON(e.When[name])))
	}
	active := "Provide a non-null value"
	if e.Optional {
		active = "Provide a value or null"
	}
	condition := fmt.Sprintf("%s when %s. Use null otherwise.", active, strings.Join(conditions, " and "))
	return strings.TrimSpace(description + " " + condition)
}

func schemaJSON(value any) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		// The schema consists only of JSON primitives and previously encoded nodes.
		panic(err)
	}
	return encoded
}
