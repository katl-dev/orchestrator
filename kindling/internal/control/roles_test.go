package control

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// Reject roles without a result schema and schema entries left without a role.
func TestDeclaredResultSchemas(t *testing.T) {
	used := map[string]bool{}
	for _, declaration := range config.Declarations() {
		if declaration.Template != "" && declaration.Schema == "" {
			continue
		}
		if declaration.Template != "" || declaration.Schema == "" || len(resultSchemas[declaration.Schema]) == 0 {
			t.Errorf("role %s: want exactly one template or registered schema, got %q and %q", declaration.Name, declaration.Template, declaration.Schema)
		}
		used[declaration.Schema] = true
	}
	for key := range resultSchemas {
		if !used[key] {
			t.Errorf("schema %s has no declared role", key)
		}
	}
}

// Reject swapping schema keys between roles even when both schemas exist.
func TestRoleSchemaKeys(t *testing.T) {
	want := map[string]string{
		config.RoleImplementer:      "",
		config.RoleReviewer:         "",
		config.RoleDesignReviewer:   "",
		config.RoleRiskyReviewer:    "",
		config.RoleChecker:          "",
		config.RolePlanner:          "planner",
		config.RoleResolver:         "resolver",
		config.RoleFixer:            "drafting",
		config.RoleRechecker:        "rechecker",
		config.RoleDesigner:         "drafting",
		config.RoleRequirementJudge: "",
		config.RoleInvestigator:     "investigator",
		config.RoleTriager:          "triager",
		config.RoleScout:            "scout",
		config.RoleArchitecture:     "architecture",
		config.RoleDiagnoser:        "diagnoser",
		config.RoleRiskJudge:        "risk-judge",
	}
	for _, declaration := range config.Declarations() {
		key, ok := want[declaration.Name]
		if !ok || declaration.Schema != key {
			t.Errorf("role %s has schema %q, want %q (declared: %t)", declaration.Name, declaration.Schema, key, ok)
		}
		delete(want, declaration.Name)
	}
	if len(want) != 0 {
		t.Errorf("missing role declarations: %v", want)
	}
}
