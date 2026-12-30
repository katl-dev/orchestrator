package requirement

import (
	"encoding/json"

	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/roles"
)

// decodeAnswer reads a result against the role's template, or says why it is
// refused.
func decodeAnswer(template *roles.Template, raw json.RawMessage) (*ledger.RequirementAnswer, []string) {
	if err := template.Validate(raw, roles.Context{}); err != nil {
		return nil, answers.Problems(err)
	}
	var answer ledger.RequirementAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, []string{err.Error()}
	}
	return &answer, nil
}
