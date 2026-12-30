package control

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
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

// Reject a mis-transcribed role fact (for example, allowing a risk judge web
// access) even when the instructions and schema still resolve.
func TestRolePredicates(t *testing.T) {
	for _, tt := range []struct {
		name    string
		matches func(string) bool
		want    []string
	}{
		{"writes", issue.Writes, []string{config.RoleImplementer, config.RoleDesigner, config.RoleInvestigator, config.RoleResolver, config.RoleFixer}},
		{"readsReferences", readsReferences, []string{config.RolePlanner, config.RoleDesigner}},
		{"mechanical", issue.MechanicalRole, []string{config.RoleResolver, config.RoleFixer}},
		{"reviews", issue.Reviews, []string{config.RoleReviewer, config.RoleDesignReviewer, config.RoleRiskyReviewer}},
		{"judges", func(role string) bool { return config.Declared(role).Judges }, []string{
			config.RoleReviewer, config.RoleDesignReviewer, config.RoleRiskyReviewer, config.RoleChecker, config.RoleRechecker,
			config.RoleTriager, config.RoleScout, config.RoleArchitecture, config.RoleDiagnoser, config.RoleRiskJudge, config.RoleRequirementJudge,
		}},
		{"spansFamilies", func(role string) bool { return config.Declared(role).SpansFamilies }, []string{config.RoleArchitecture, config.RoleDiagnoser}},
		{"optional", func(role string) bool { return config.Declared(role).Optional }, []string{config.RoleDiagnoser, config.RoleRiskJudge}},
		{"failuresExempt", func(role string) bool { return config.Declared(role).FailuresExempt }, []string{config.RoleRiskJudge, config.RoleRequirementJudge}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, declaration := range config.Declarations() {
				if tt.matches(declaration.Name) {
					got = append(got, declaration.Name)
				}
			}
			slices.Sort(got)
			slices.Sort(tt.want)
			if !slices.Equal(got, tt.want) {
				t.Errorf("roles = %q, want %q", got, tt.want)
			}
			if tt.matches(issue.RoleKindling) {
				t.Errorf("undeclared role %s matches predicate", issue.RoleKindling)
			}
		})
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
