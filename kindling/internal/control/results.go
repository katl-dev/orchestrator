package control

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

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

// Result schemas. Every property is required and no other is allowed, which is
// what the strictest structured-output mode among the harnesses demands.
var (
	// resolverSchema is the result of a role that only resolves markers.
	resolverSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "summary", "commit_subject", "commit_body", "need"],
  "properties": {
    "status": {"type": "string", "enum": ["done", "stopped"]},
    "summary": {"type": "string"},
    "commit_subject": {"type": "string"},
    "commit_body": {"type": "string"},
    "need": ` + answers.NeedSchema + `
  }
}`)
	// draftingSchema is the result of the designer and the fixer, and of the
	// implementer's handover turn. The implementer's own result derives from its
	// role template.
	draftingSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "summary", "commit_subject", "commit_body", "need", "drafts"],
  "properties": {
    "status": {"type": "string", "enum": ["done", "stopped"]},
    "summary": {"type": "string"},
    "commit_subject": {"type": "string"},
    "commit_body": {"type": "string"},
    "need": `+answers.NeedSchema+`,
    "drafts": {
      "type": "array",
      "items": DRAFT_ITEM
    }
  }
}`, "DRAFT_ITEM", draftItem(`"task", "design", "spike", "epic"`)))
	investigatorSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "answer", "summary", "commit_subject", "commit_body", "followups", "need"],
  "properties": {
    "status": {"type": "string", "enum": ["done", "stopped"]},
    "answer": {"type": "string", "enum": ["answered", "inconclusive", ""]},
    "summary": {"type": "string"},
    "commit_subject": {"type": "string"},
    "commit_body": {"type": "string"},
    "followups": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["key", "kind", "title", "body", "blocks", "after"],
        "properties": {
          "key": {"type": "string"},
          "kind": {"type": "string", "enum": ["task", "design", "spike"]},
          "title": {"type": "string"},
          "body": {"type": "string"},
          "blocks": {"type": "array", "items": {"type": "integer"}},
          "after": {"type": "array", "items": {"type": "integer"}}
        }
      }
    },
    "need": ` + answers.NeedSchema + `
  }
}`)
)

func validateFollowups(spawned bool, dependants []int, f []issue.Followup) []string {
	var problems []string
	if len(f) > 5 {
		problems = append(problems, "at most five follow-ups are allowed")
	}
	for i, entry := range f {
		problem := func(detail string) {
			problems = append(problems, fmt.Sprintf("follow-up %d (%q): %s", i+1, entry.Key, detail))
		}
		switch entry.Kind {
		case issue.DraftTask, issue.DraftDesign:
		case issue.DraftSpike:
			if spawned {
				problem("a filed spike cannot ask for another spike")
			}
		default:
			problem("kind must be task, design or spike")
		}
		if strings.TrimSpace(entry.Title) == "" || strings.ContainsFunc(entry.Title, unicode.IsControl) || utf8.RuneCountInString(entry.Title) > 120 {
			problem("title must be one non-empty line of at most 120 characters")
		}
		if utf8.RuneCountInString(entry.Body) > 4000 || !hasDoneWhen(entry.Body) {
			problem("body must be at most 4,000 characters and contain a " + issue.DoneWhenHeading + " line")
		}
		for _, n := range entry.Blocks {
			if !slices.Contains(dependants, n) {
				problem(fmt.Sprintf("#%d is outside the brief's dependants", n))
			}
		}
		for _, n := range entry.After {
			if n < 1 || n > i {
				problem(fmt.Sprintf("after position %d must name an earlier follow-up", n))
			}
		}
	}
	return problems
}

// draftItem is draftItemSchema with the kinds a draft may have.
func draftItem(kinds string) string {
	return strings.ReplaceAll(draftItemSchema, "KINDS", kinds)
}
