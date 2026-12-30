package answers

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// NeedSchema is the schema of a result's need.
const NeedSchema = `{
	"type": "object",
	"additionalProperties": false,
	"required": ["kind", "summary", "what", "why", "issue", "tools", "state", "suggest", "category", "scope", "do"],
	"properties": {
		"kind": {"type": "string", "enum": ["", "` + issue.NeedEnvironment + `", "` + issue.NeedHandover + `", "` + issue.NeedPrerequisite + `", "` + issue.NeedDesign + `", "` + issue.NeedSplit + `", "` + issue.NeedMaintainer + `"]},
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

var toolName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

func ValidateNeed(role string, n issue.Need) []string {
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
	if (n.Kind == issue.NeedEnvironment || n.Kind == issue.NeedHandover) &&
		role != config.RoleImplementer && role != config.RoleDesigner && role != config.RoleFixer {
		problems = append(problems, fmt.Sprintf("the %s cannot request %s", role, n.Kind))
	}
	if n.Kind == issue.NeedSplit && role != config.RolePlanner {
		problems = append(problems, fmt.Sprintf("the %s cannot request %s", role, n.Kind))
	}
	if n.Kind == issue.NeedMaintainer && n.Category == issue.CategoryRequirement {
		if n.Scope != issue.RequirementLocal && n.Scope != issue.RequirementReserved {
			problems = append(problems, "requirement needs scope local or reserved")
		}
	} else if n.Scope != "" {
		problems = append(problems, "scope must be null outside a maintainer requirement need")
	}
	switch n.Kind {
	case issue.NeedEnvironment:
		if len(n.Tools) == 0 {
			problems = append(problems, "environment needs at least one tool")
		}
		for _, name := range n.Tools {
			if !toolName.MatchString(name) {
				problems = append(problems, fmt.Sprintf("%q is not a command name", name))
			}
		}
	case issue.NeedHandover:
		if strings.TrimSpace(n.State) == "" {
			problems = append(problems, "handover needs the worktree state")
		}
		switch n.Suggest {
		case "retry", "design", "split":
		default:
			problems = append(problems, "handover must suggest retry, design or split")
		}
	case issue.NeedSplit:
		if strings.TrimSpace(n.State) == "" {
			problems = append(problems, "split needs what remains in state")
		}
	case issue.NeedMaintainer:
		if !slices.Contains(issue.StatementCategories, n.Category) {
			problems = append(problems, "maintainer needs a valid category")
		}
		if strings.TrimSpace(n.Do) == "" {
			problems = append(problems, "maintainer needs steps in do")
		}
	case issue.NeedPrerequisite, issue.NeedDesign:
	default:
		problems = append(problems, fmt.Sprintf("unknown need kind %q", n.Kind))
	}
	return problems
}
