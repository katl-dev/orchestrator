package ledger_test

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Reject a mis-transcribed role fact (for example, allowing a risk judge web
// access) even when the instructions and schema still resolve.
func TestRolePredicates(t *testing.T) {
	for _, tt := range []struct {
		name    string
		matches func(string) bool
		want    []string
	}{
		{"writes", ledger.Writes, []string{config.RoleImplementer, config.RoleDesigner, config.RoleInvestigator, config.RoleResolver, config.RoleFixer}},
		{"mechanical", ledger.MechanicalRole, []string{config.RoleResolver, config.RoleFixer}},
		{"reviews", ledger.Reviews, []string{config.RoleReviewer, config.RoleDesignReviewer, config.RoleRiskyReviewer}},
		{
			"judges",
			func(role string) bool { return config.Declared(role).Judges },
			[]string{
				config.RoleReviewer,
				config.RoleDesignReviewer,
				config.RoleRiskyReviewer,
				config.RoleChecker,
				config.RoleRechecker,
				config.RoleTriager,
				config.RoleScout,
				config.RoleArchitecture,
				config.RoleDiagnoser,
				config.RoleRiskJudge,
				config.RoleRequirementJudge,
			},
		},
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
			if tt.matches(ledger.RoleKindling) {
				t.Errorf("undeclared role %s matches predicate", ledger.RoleKindling)
			}
		})
	}
}
