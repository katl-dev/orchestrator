package spread

import "github.com/katl-dev/orchestrator/roles"

// Evidence is the citation and coverage context of a measured candidate.
type Evidence = roles.SpreadEvidence

// ValidateAnswers checks the full judgment against the evidence supplied.
func ValidateAnswers(candidates []Evidence, answers []roles.SpreadAnswer, render func(roles.SpreadAnswer) error) []string {
	return roles.ValidateSpreadAnswers(candidates, answers, render)
}
