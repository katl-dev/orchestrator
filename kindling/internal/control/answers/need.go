package answers

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// NeedSchema is the schema of a result's need.
const NeedSchema = `{
	"type": "object",
	"additionalProperties": false,
	"required": ["kind", "summary", "what", "why", "issue", "tools", "state", "suggest", "category", "scope", "do"],
	"properties": {
		"kind": {"type": "string", "enum": ["", "` + ledger.NeedEnvironment + `", "` + ledger.NeedHandover + `", "` + ledger.NeedPrerequisite + `", "` + ledger.NeedDesign + `", "` + ledger.NeedSplit + `", "` + ledger.NeedMaintainer + `"]},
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

func ValidateNeed(role string, n ledger.Need) []string {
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
	if (n.Kind == ledger.NeedEnvironment || n.Kind == ledger.NeedHandover) &&
		role != config.RoleImplementer && role != config.RoleDesigner && role != config.RoleFixer {
		problems = append(problems, fmt.Sprintf("the %s cannot request %s", role, n.Kind))
	}
	if n.Kind == ledger.NeedSplit && role != config.RolePlanner {
		problems = append(problems, fmt.Sprintf("the %s cannot request %s", role, n.Kind))
	}
	if n.Kind == ledger.NeedMaintainer && n.Category == ledger.CategoryRequirement {
		if n.Scope != ledger.RequirementLocal && n.Scope != ledger.RequirementReserved {
			problems = append(problems, "requirement needs scope local or reserved")
		}
	} else if n.Scope != "" {
		problems = append(problems, "scope must be null outside a maintainer requirement need")
	}
	switch n.Kind {
	case ledger.NeedEnvironment:
		if len(n.Tools) == 0 {
			problems = append(problems, "environment needs at least one tool")
		}
		for _, name := range n.Tools {
			if !toolName.MatchString(name) {
				problems = append(problems, fmt.Sprintf("%q is not a command name", name))
			}
		}
	case ledger.NeedHandover:
		if strings.TrimSpace(n.State) == "" {
			problems = append(problems, "handover needs the worktree state")
		}
		switch n.Suggest {
		case "retry", "design", "split":
		default:
			problems = append(problems, "handover must suggest retry, design or split")
		}
	case ledger.NeedSplit:
		if strings.TrimSpace(n.State) == "" {
			problems = append(problems, "split needs what remains in state")
		}
	case ledger.NeedMaintainer:
		if !slices.Contains(issue.StatementCategories, n.Category) {
			problems = append(problems, "maintainer needs a valid category")
		}
		if strings.TrimSpace(n.Do) == "" {
			problems = append(problems, "maintainer needs steps in do")
		}
	case ledger.NeedPrerequisite, ledger.NeedDesign:
	default:
		problems = append(problems, fmt.Sprintf("unknown need kind %q", n.Kind))
	}
	return problems
}

// LocalRequirementStop reports whether a is a stop that the Requirement judge
// may be granted to settle: an author's own, naming a valid local conflict.
func LocalRequirementStop(a *ledger.Attempt) bool {
	if !ledger.RequirementStop(a) || !a.Class().Active(ledger.KindAuthor) || a.Need.Scope != ledger.RequirementLocal ||
		a.Purpose == ledger.PurposeCeilingRecovery || a.Purpose == ledger.PurposeCeilingRemainder {
		return false
	}
	switch a.Role {
	case config.RolePlanner, ledger.RoleArchitect, config.RoleImplementer, config.RoleDesigner, config.RoleInvestigator:
		return len(ValidateNeed(a.Role, *a.Need)) == 0
	default:
		return false
	}
}
