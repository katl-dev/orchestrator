package jobstest

import (
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

// SpreadAnswer is a judgment of one spread candidate.
func SpreadAnswer(c spread.Candidate, decision string) roles.SpreadAnswer {
	return roles.SpreadAnswer{
		Candidates: []roles.SpreadCitation{{Candidate: c.ID, Evidence: []string{"1", "2"}}},
		Decision:   decision,
		Reason:     "The callers all share the same resolver choice.",
		Obligation: "Resolve the repository name",
		NextEdit:   "Change which resolver all callers use.",
		Cost:       "One shared resolver removes edits to every caller.",
	}
}

// SpreadIssue is a judgment that c needs an issue, with its correction.
func SpreadIssue(c spread.Candidate) roles.SpreadAnswer {
	a := SpreadAnswer(c, "issue")
	a.Correction = &roles.SpreadCorrection{
		Title:      "Centralize role registration",
		Kind:       "task",
		Planning:   "plan",
		Change:     "Use one role registry while preserving dispatch and validation.",
		Acceptance: "A new role is registered and dispatched by extending one list.",
	}
	return a
}
