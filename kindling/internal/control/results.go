package control

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/roles"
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

const needSchema = `{
	"type": "object",
	"additionalProperties": false,
	"required": ["kind", "summary", "what", "why", "issue", "tools", "state", "suggest", "category", "scope", "do"],
	"properties": {
		"kind": {"type": "string", "enum": ["", "` + needEnvironment + `", "` + needHandover + `", "` + needPrerequisite + `", "` + needDesign + `", "` + needSplit + `", "` + needMaintainer + `"]},
		"summary": {"type": "string"},
		"what": {"type": "string"},
		"why": {"type": "string"},
		"issue": {"type": "integer"},
		"tools": {"type": "array", "items": {"type": "string"}},
		"state": {"type": "string"},
		"suggest": {"type": "string"},
		"category": {"type": "string"},
		"scope": {"anyOf": [{"type": "string", "enum": ["local", "reserved"]}, {"type": "null"}], "description": "Use local or reserved only for a maintainer requirement need. Otherwise null."},
		"do": {"type": "string"}
	}
}`

const metProperty = `"met": {"type": "object", "additionalProperties": false, "required": ["account", "refs"], "properties": {"account": {"type": "string"}, "refs": {"type": "array", "items": {"type": "string"}}}}`

const locationSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["path", "line"],
  "properties": {"path": {"type": "string"}, "line": {"type": "integer"}}
}`

const rangeSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["path", "line", "lines"],
  "properties": {"path": {"type": "string"}, "line": {"type": "integer"}, "lines": {"type": "integer"}}
}`

var scoutSchema = json.RawMessage(strings.NewReplacer("RANGE_ITEM", rangeSchema, "LOCATION_ITEM", locationSchema).Replace(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["searched", "candidates"],
  "properties": {
    "searched": {"type": "array", "items": {"type": "string"}},
    "candidates": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["added", "does", "sites", "designs"],
        "properties": {
          "added": RANGE_ITEM,
          "does": {"type": "string"},
          "sites": {
            "type": "array",
            "items": {
              "type": "object",
              "additionalProperties": false,
              "required": ["at", "does", "used", "callers", "differs"],
              "properties": {
                "at": RANGE_ITEM,
                "does": {"type": "string"},
                "used": {"type": "string"},
                "callers": {"type": "array", "items": LOCATION_ITEM},
                "differs": {"type": "string"}
              }
            }
          },
          "designs": {"type": "array", "items": LOCATION_ITEM}
        }
      }
    }
  }
}`))

var architectureSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "more", "summary", "instances", "spread_answers"],
  "properties": {
    "status": {"type": "string", "enum": ["judged", "more"]},
    "spread_answers": `+roles.SpreadAnswersSchema+`,
    "more": {"type": "string"},
    "summary": {"type": "string"},
    "instances": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["what", "added", "existing", "relation", "risk", "divergence", "cost", "decision", "reason", "revisit"],
        "properties": {
          "what": {"type": "string"},
          "added": LOCATION_ITEM,
          "existing": {"type": "array", "items": LOCATION_ITEM},
          "relation": {"type": "string", "enum": ["duplicate", "similar"]},
          "risk": {"type": "string", "enum": ["none", "latent", "present"]},
          "divergence": {"type": "string"},
          "cost": {"type": "string"},
          "decision": {"type": "string", "enum": ["leave", "consolidate", "issue"]},
          "reason": {"type": "string"},
          "revisit": {"type": "string"}
        }
      }
    }
  }
}`, "LOCATION_ITEM", locationSchema))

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
    "need": ` + needSchema + `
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
    "need": `+needSchema+`,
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
    "need": ` + needSchema + `
  }
}`)
	plannerSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "plan", "need", "met", "excluded_outcome"],
  "properties": {
    "status": {"type": "string", "enum": ["plan", "stopped", "met"]},
    "plan": {"type": "string"},
    "excluded_outcome": {"type": ["string", "null"]},
    MET_PROPERTY,
    "need": `+needSchema+`
  }
}`, "MET_PROPERTY", metProperty))

	riskJudgeSchema = json.RawMessage(`{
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

	recheckerSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["verdict", "summary"],
  "properties": {
    "verdict": {"type": "string", "enum": ["holds", "stale"]},
    "summary": {"type": "string"}
  }
}`)

	// Deliberate duplication: diagnoserSchema states the fields that its actions
	// share with these. See there for when to join them.
	triagerSchema = json.RawMessage(strings.ReplaceAll(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["action", "reason", "issue", "title", "body", "blocked_by", "release_dependants", "defect", "guidance", "replacement_body", "pr_disposition", "evidence", "kindling_change", "summary", "why", "do", "category", "moved_outcome"],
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
    "pr_disposition": {"type": "string", "enum": ["", "keep", "close"]},
    "kindling_change": {"type": "boolean"}
  }
}`, "STATEMENT_CATEGORIES", `"", "`+strings.Join(statementCategories, `", "`)+`"`))
)

type recheckerResult struct {
	Verdict string `json:"verdict"`
	Summary string `json:"summary"`
}

type plannerResult struct {
	ExcludedOutcome string   `json:"excluded_outcome"`
	Status          string   `json:"status"`
	Plan            string   `json:"plan"`
	Need            Need     `json:"need"`
	Met             metClaim `json:"met"`
}

type metClaim struct {
	Account string   `json:"account"`
	Refs    []string `json:"refs"`
}

type implementerResult struct {
	Status        string `json:"status"`
	Summary       string `json:"summary"`
	CommitSubject string `json:"commit_subject"`
	CommitBody    string `json:"commit_body"`
	Need          Need   `json:"need"`
	// Drafts is what the drafting schema adds: the designer's issues, or the
	// follow-ups of an implementer or a fixer.
	Drafts       draftSet              `json:"drafts,omitempty"`
	Met          metClaim              `json:"met,omitzero"`
	Decisions    []roles.DecisionGroup `json:"decisions,omitzero"`
	Consolidated []string              `json:"consolidated,omitempty"`
}

var toolName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

func validateNeed(role string, n Need) []string {
	var problems []string
	for _, field := range []struct {
		name, value string
		limit       int
	}{
		{"summary", n.Summary, 120},
		{"what", n.What, 4000},
		{"why", n.Why, 4000},
	} {
		if strings.TrimSpace(field.value) == "" || utf8.RuneCountInString(field.value) > field.limit {
			problems = append(problems, fmt.Sprintf("%s must contain 1 to %d characters", field.name, field.limit))
		}
	}
	if strings.ContainsAny(n.Summary, "\r\n") {
		problems = append(problems, "summary must be one line")
	}
	if (n.Kind == needEnvironment || n.Kind == needHandover) &&
		role != config.RoleImplementer && role != config.RoleDesigner && role != config.RoleFixer {
		problems = append(problems, fmt.Sprintf("the %s cannot request %s", role, n.Kind))
	}
	if n.Kind == needSplit && role != config.RolePlanner {
		problems = append(problems, fmt.Sprintf("the %s cannot request %s", role, n.Kind))
	}
	if n.Kind == needMaintainer && n.Category == categoryRequirement {
		if n.Scope != requirementLocal && n.Scope != requirementReserved {
			problems = append(problems, "requirement needs scope local or reserved")
		}
	} else if n.Scope != "" {
		problems = append(problems, "scope must be null outside a maintainer requirement need")
	}
	switch n.Kind {
	case needEnvironment:
		if len(n.Tools) == 0 {
			problems = append(problems, "environment needs at least one tool")
		}
		for _, name := range n.Tools {
			if !toolName.MatchString(name) {
				problems = append(problems, fmt.Sprintf("%q is not a command name", name))
			}
		}
	case needHandover:
		if strings.TrimSpace(n.State) == "" {
			problems = append(problems, "handover needs the worktree state")
		}
		switch n.Suggest {
		case "retry", "design", "split":
		default:
			problems = append(problems, "handover must suggest retry, design or split")
		}
	case needSplit:
		if strings.TrimSpace(n.State) == "" {
			problems = append(problems, "split needs what remains in state")
		}
	case needMaintainer:
		if !slices.Contains(statementCategories, n.Category) {
			problems = append(problems, "maintainer needs a valid category")
		}
		if strings.TrimSpace(n.Do) == "" {
			problems = append(problems, "maintainer needs steps in do")
		}
	case needPrerequisite, needDesign:
	default:
		problems = append(problems, fmt.Sprintf("unknown need kind %q", n.Kind))
	}
	return problems
}

type investigatorResult struct {
	Status        string     `json:"status"` // done or stopped
	Answer        string     `json:"answer"` // answered or inconclusive
	Summary       string     `json:"summary"`
	CommitSubject string     `json:"commit_subject"`
	CommitBody    string     `json:"commit_body"`
	Followups     []Followup `json:"followups"`
	Need          Need       `json:"need"`
}

type Followup struct {
	Key    string `json:"key"`    // a slug that stays the same when the Investigator runs again
	Kind   string `json:"kind"`   // task, design or spike
	Title  string `json:"title"`  // one line, at most 120 characters
	Body   string `json:"body"`   // at most 4,000 characters, containing the required line
	Blocks []int  `json:"blocks"` // dependants of the spike that must wait for it
	After  []int  `json:"after"`  // one-based positions of earlier follow-ups that must land first
}

func validateFollowups(spawned bool, dependants []int, f []Followup) []string {
	var problems []string
	if len(f) > 5 {
		problems = append(problems, "at most five follow-ups are allowed")
	}
	for i, entry := range f {
		problem := func(detail string) {
			problems = append(problems, fmt.Sprintf("follow-up %d (%q): %s", i+1, entry.Key, detail))
		}
		switch entry.Kind {
		case draftTask, draftDesign:
		case draftSpike:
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
			problem("body must be at most 4,000 characters and contain a " + doneWhenHeading + " line")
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

func followupDraft(f Followup, areas []string, blocks []int) draft {
	return draft{Key: f.Key, Title: f.Title, Body: f.Body, Kind: f.Kind, Areas: areas, Blocks: blocks, After: slices.Clone(f.After)}
}

// draftItem is draftItemSchema with the kinds a draft may have.
func draftItem(kinds string) string {
	return strings.ReplaceAll(draftItemSchema, "KINDS", kinds)
}
