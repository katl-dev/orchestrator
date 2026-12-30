package decidetest

import (
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Deliberate duplication: ledger/builders_test.go and author/builders_test.go
// build the same ledger rows. A test support package they can all import is
// worth it once their callers need one shape of them.

func Impl(outcome, head string, cost float64) ledger.Attempt {
	return ledger.Attempt{Role: config.RoleImplementer, Profile: "claude/sonnet/medium", Outcome: outcome, Head: head, Cost: cost}
}

func Reviewed(verdict string) ledger.Attempt {
	return ledger.Attempt{Role: config.RoleReviewer, Profile: "codex/sol/medium", Outcome: verdict, Head: "h1"}
}

func ReviewedPlan(verdict string) ledger.Attempt {
	a := Reviewed(verdict)
	a.Plan = true
	return a
}

var PlanStarted = time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)

func Planned() ledger.Attempt {
	return ledger.Attempt{Role: config.RolePlanner, Profile: "claude/opus/high", Outcome: ledger.OutcomeDone, Started: PlanStarted}
}

// InForce is the plan comment Planned wrote.
var InForce = &issue.Plan{Started: PlanStarted}

type RowOption func(*ledger.Attempt)

func WithHead(head string) RowOption { return func(a *ledger.Attempt) { a.Head = head } }

func WithFrom(from string) RowOption { return func(a *ledger.Attempt) { a.From = from } }

func WithStarted(started time.Time) RowOption { return func(a *ledger.Attempt) { a.Started = started } }

func WithProfile(profile string) RowOption { return func(a *ledger.Attempt) { a.Profile = profile } }

func WithDetail(detail string) RowOption { return func(a *ledger.Attempt) { a.Detail = detail } }

func WithCost(cost float64) RowOption { return func(a *ledger.Attempt) { a.Cost = cost } }

// AttemptRow also represents an attempt that has not yet ended.
func AttemptRow(role string, opts ...RowOption) ledger.Attempt {
	a := ledger.Attempt{Role: role}
	for _, opt := range opts {
		opt(&a)
	}
	return a
}

func EndedRow(role, outcome string, opts ...RowOption) ledger.Attempt {
	a := AttemptRow(role, opts...)
	a.Outcome = outcome
	return a
}

func DoneRow(role string, opts ...RowOption) ledger.Attempt {
	return EndedRow(role, ledger.OutcomeDone, opts...)
}

func FailedRow(role, detail string, opts ...RowOption) ledger.Attempt {
	return EndedRow(role, ledger.OutcomeFailed, append([]RowOption{WithDetail(detail)}, opts...)...)
}

func StoppedRow(role string, need ledger.Need, opts ...RowOption) ledger.Attempt {
	a := ledger.Attempt{Role: role}
	a.Stop(need)
	for _, opt := range opts {
		opt(&a)
	}
	return a
}

func OperatorStoppedRow(role string, opts ...RowOption) ledger.Attempt {
	return EndedRow(role, ledger.OutcomeStopped, opts...)
}

func ReviewRow(role, verdict, head string, opts ...RowOption) ledger.Attempt {
	return EndedRow(role, verdict, append([]RowOption{WithHead(head)}, opts...)...)
}

func TriageRow(decision ledger.Triage, opts ...RowOption) ledger.Attempt {
	a := DoneRow(config.RoleTriager, opts...)
	a.Triage = &decision
	return a
}

func KindlingRow(outcome string, opts ...RowOption) ledger.Attempt {
	return EndedRow(ledger.RoleKindling, outcome, opts...)
}

func RebasedRow(from, head string, opts ...RowOption) ledger.Attempt {
	return KindlingRow(ledger.OutcomeRebased, append([]RowOption{WithFrom(from), WithHead(head)}, opts...)...)
}

func Implemented(head string, cost float64) ledger.Attempt {
	return Impl(ledger.OutcomeDone, head, cost)
}

func FailedImpl(head string, cost float64) ledger.Attempt {
	return Impl(ledger.OutcomeFailed, head, cost)
}

func DesignDone(head string) ledger.Attempt {
	return Designed(ledger.OutcomeDone, head)
}

func FixDone(from, head string) ledger.Attempt {
	return Fixed(ledger.OutcomeDone, from, head)
}
