package control

import (
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/roles"
)

// donePush records the outcome a checked push will settle to once it lands.
func donePush(start, end, attempt int) *issue.PendingPush {
	return &issue.PendingPush{Start: start, End: end, Attempt: attempt, Outcome: ledger.OutcomeDone}
}

// plannerResult is what a scripted planner returns.
//
// Deliberate duplication: result in jobs/plan decodes the same. Join them if
// the job's answer is exported.
type plannerResult struct {
	ExcludedOutcome string          `json:"excluded_outcome"`
	Status          string          `json:"status"`
	Plan            string          `json:"plan"`
	Need            ledger.Need     `json:"need"`
	Met             author.MetClaim `json:"met"`
}

// renderPlan is the comment of a plan that a test seeds.
//
// Deliberate duplication: render in jobs/plan writes the same. Join them if
// these tests can seed plans by running the job.
func renderPlan(p issue.Plan) string {
	return fmt.Sprintf("**Kindling plan** by `%s`\n\n%s", p.Profile, issue.Neutralise(p.Text))
}

// archResult is what a scripted architectural review returns.
//
// Deliberate duplication: result in jobs/architecture decodes the same. Join them
// if the job's answer is exported.
type archResult struct {
	Status        string               `json:"status"`
	More          string               `json:"more"`
	Summary       string               `json:"summary"`
	Instances     []ledger.Instance    `json:"instances"`
	SpreadAnswers []roles.SpreadAnswer `json:"spread_answers"`
}
