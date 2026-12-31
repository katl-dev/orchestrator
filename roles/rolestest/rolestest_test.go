package rolestest_test

import (
	"encoding/json"
	"testing"

	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

// A missing inactive property or a field inconsistent with the status
// would make the fixture unusable under the current role template.
func TestResultsMatchRoleTemplates(t *testing.T) {
	const journey = `{"goal":"Use the parser","nodes":"1","config":"One node","before":null,"steps":["Parse input"],"expect":["Input is accepted"],"try":["Repeat parsing","Parse empty input"],"mode":"full"}`
	implementerWithJourney := rolestest.Implementer(map[string]any{"journey": json.RawMessage(journey)})
	for _, tc := range []struct {
		name, role, result string
	}{
		{"plan", "planner", rolestest.Planner(nil)},
		{"implementation", "implementer", rolestest.Implementer(nil)},
		{"fix", "debugger", rolestest.Debugger(nil)},
		{
			"journey only",
			"planner",
			rolestest.Planner(map[string]any{
				"status":  "journey",
				"steps":   nil,
				"risk":    nil,
				"journey": json.RawMessage(journey),
			}),
		},
		{"implementation with journey", "implementer", implementerWithJourney},
	} {
		t.Run(tc.name, func(t *testing.T) {
			template, err := roles.Load(tc.role)
			if err != nil {
				t.Fatal(err)
			}
			if err := template.Validate([]byte(tc.result), roles.Context{}); err != nil {
				t.Fatal(err)
			}
		})
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(implementerWithJourney), &fields); err != nil {
		t.Fatal(err)
	}
	if got := string(fields["journey"]); got != journey {
		t.Errorf("journey = %s, want %s", got, journey)
	}
	if _, ok := fields["summary"]; !ok {
		t.Error("the journey override dropped the default summary")
	}
}
