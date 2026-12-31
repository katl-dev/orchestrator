package author

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Result schemas. Every property is required and no other is allowed, which is
// what the strictest structured-output mode among the harnesses demands.
var (
	// ResolverSchema is the result of a role that only resolves markers.
	ResolverSchema = answers.MustOwnershipSchema(json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "summary", "commit_subject", "commit_body", "need"],
  "properties": {
    "status": {"type": "string", "enum": ["done", "stopped"]},
    "summary": {"type": "string"},
    "commit_subject": {"type": "string"},
    "commit_body": {"type": "string"},
    "need": `+answers.NeedSchema+`
  }
}`), true)
	// FixerSchema adds the author's account to the draft-capable result.
	FixerSchema = answers.MustOwnershipSchema(DraftingSchema, true)
	// DraftingSchema is the designer's result. The implementer derives its
	// result from its role template.
	DraftingSchema = json.RawMessage(strings.ReplaceAll(`{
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
}`, "DRAFT_ITEM", answers.DraftItem(`"task", "design", "spike", "epic"`)))
	// InvestigatorSchema is the result of the investigator.
	InvestigatorSchema = json.RawMessage(`{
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

func validateFollowups(spawned bool, dependants []int, f []ledger.Followup) []string {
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
		if utf8.RuneCountInString(entry.Body) > 4000 || !issue.HasDoneWhen(entry.Body) {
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
