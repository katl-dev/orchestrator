package control

import (
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/plan"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/roles"
)

// donePush records the outcome a checked push will settle to once it lands.
func donePush(start, end, attempt int) *issue.PendingPush {
	return &issue.PendingPush{Start: start, End: end, Attempt: attempt, Outcome: ledger.OutcomeDone}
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

// mechanicalAccount is the account of a code change that changes no decision.
var mechanicalAccount = roles.AuthorOwnership{DecisionOwners: mechanicalOwners, Repairs: []roles.OwnershipRepair{}}

// mechanicalOwners is the account of a plan that changes no decision.
var mechanicalOwners = roles.DecisionOwners{Change: new(roles.MechanicalChange), Owners: []roles.OwnerRow{}}

type plannerResult = plan.Result
