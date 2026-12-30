package control

import (
	"fmt"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/roles"
)

// Deliberate duplication: ledger/builders_test.go and author/builders_test.go
// build the same ledger rows. A test support package is worth it once their
// callers need one shape of them.

func impl(outcome, head string, cost float64) ledger.Attempt {
	return ledger.Attempt{Role: config.RoleImplementer, Profile: "claude/sonnet/medium", Outcome: outcome, Head: head, Cost: cost}
}

func reviewed(verdict string) ledger.Attempt {
	return ledger.Attempt{Role: config.RoleReviewer, Profile: "codex/sol/medium", Outcome: verdict, Head: "h1"}
}

func reviewedPlan(verdict string) ledger.Attempt {
	a := reviewed(verdict)
	a.Plan = true
	return a
}

var planStarted = time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)

func planned() ledger.Attempt {
	return ledger.Attempt{Role: config.RolePlanner, Profile: "claude/opus/high", Outcome: ledger.OutcomeDone, Started: planStarted}
}

// inForce is the plan comment planned() wrote.
var inForce = &issue.Plan{Started: planStarted}

type rowOption func(*ledger.Attempt)

func withHead(head string) rowOption          { return func(a *ledger.Attempt) { a.Head = head } }
func withFrom(from string) rowOption          { return func(a *ledger.Attempt) { a.From = from } }
func withStarted(started time.Time) rowOption { return func(a *ledger.Attempt) { a.Started = started } }

func withProfile(profile string) rowOption { return func(a *ledger.Attempt) { a.Profile = profile } }

func withDetail(detail string) rowOption { return func(a *ledger.Attempt) { a.Detail = detail } }
func withCost(cost float64) rowOption    { return func(a *ledger.Attempt) { a.Cost = cost } }

// attemptRow also represents an attempt that has not yet ended.
func attemptRow(role string, opts ...rowOption) ledger.Attempt {
	a := ledger.Attempt{Role: role}
	for _, opt := range opts {
		opt(&a)
	}
	return a
}

func endedRow(role, outcome string, opts ...rowOption) ledger.Attempt {
	a := attemptRow(role, opts...)
	a.Outcome = outcome
	return a
}

func doneRow(role string, opts ...rowOption) ledger.Attempt {
	return endedRow(role, ledger.OutcomeDone, opts...)
}

func failedRow(role, detail string, opts ...rowOption) ledger.Attempt {
	return endedRow(role, ledger.OutcomeFailed, append([]rowOption{withDetail(detail)}, opts...)...)
}

func stoppedRow(role string, need ledger.Need, opts ...rowOption) ledger.Attempt {
	a := ledger.Attempt{Role: role}
	a.Stop(need)
	for _, opt := range opts {
		opt(&a)
	}
	return a
}

func operatorStoppedRow(role string, opts ...rowOption) ledger.Attempt {
	return endedRow(role, ledger.OutcomeStopped, opts...)
}

func reviewRow(role, verdict, head string, opts ...rowOption) ledger.Attempt {
	return endedRow(role, verdict, append([]rowOption{withHead(head)}, opts...)...)
}

func triageRow(decision ledger.Triage, opts ...rowOption) ledger.Attempt {
	a := doneRow(config.RoleTriager, opts...)
	a.Triage = &decision
	return a
}

func kindlingRow(outcome string, opts ...rowOption) ledger.Attempt {
	return endedRow(ledger.RoleKindling, outcome, opts...)
}

func rebasedRow(from, head string, opts ...rowOption) ledger.Attempt {
	return kindlingRow(ledger.OutcomeRebased, append([]rowOption{withFrom(from), withHead(head)}, opts...)...)
}

func implemented(head string, cost float64) ledger.Attempt {
	return impl(ledger.OutcomeDone, head, cost)
}

func failedImpl(head string, cost float64) ledger.Attempt {
	return impl(ledger.OutcomeFailed, head, cost)
}

func designDone(head string) ledger.Attempt {
	return designed(ledger.OutcomeDone, head)
}

func fixDone(from, head string) ledger.Attempt {
	return fixed(ledger.OutcomeDone, from, head)
}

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
