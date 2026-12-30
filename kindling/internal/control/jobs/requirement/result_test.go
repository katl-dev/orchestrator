package requirement

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/roles"
)

func TestRequirementJudgeResultValidation(t *testing.T) {
	template, err := roles.Load(config.RoleRequirementJudge)
	if err != nil {
		t.Fatal(err)
	}
	const replacement = "Only the remainder waits for the recorded rewrite."
	decision := `{"action":"decide","reason":"Both requirements must hold.","evidence":"The admission rules.",` +
		`"original":"The admission clause.","replacement":"` + replacement + `","rejected":"The other option blocks the remainder.",` +
		`"question":null,"missing":null,"steps":null}`
	if answer, problems := decodeAnswer(template, json.RawMessage(decision)); answer == nil {
		t.Fatalf("refused a valid judgment: %v", problems)
	}
	for _, tc := range []struct{ name, raw string }{
		{"unavailable action", strings.Replace(decision, "\"decide\"", "\"approve\"", 1)},
		{"missing replacement", strings.Replace(decision, "\""+replacement+"\"", "null", 1)},
		{"blank evidence", strings.Replace(decision, "The admission rules.", " ", 1)},
		{"inactive field", strings.Replace(decision, "\"question\":null", "\"question\":\"ask again\"", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if answer, problems := decodeAnswer(template, json.RawMessage(tc.raw)); answer != nil || len(problems) == 0 {
				t.Fatalf("accepted an invalid judgment: %+v", answer)
			}
		})
	}
}
