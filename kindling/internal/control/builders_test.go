package control

import (
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

func impl(outcome, head string, cost float64) Attempt {
	return Attempt{Role: config.RoleImplementer, Profile: "claude/sonnet/medium", Outcome: outcome, Head: head, Cost: cost}
}

func reviewed(verdict string) Attempt {
	return Attempt{Role: config.RoleReviewer, Profile: "codex/sol/medium", Outcome: verdict, Head: "h1"}
}

func reviewedPlan(verdict string) Attempt {
	a := reviewed(verdict)
	a.Plan = true
	return a
}

var planStarted = time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)

func planned() Attempt {
	return Attempt{Role: config.RolePlanner, Profile: "claude/opus/high", Outcome: outcomeDone, Started: planStarted}
}

// inForce is the plan comment planned() wrote.
var inForce = &Plan{Started: planStarted}

type rowOption func(*Attempt)

func withHead(head string) rowOption          { return func(a *Attempt) { a.Head = head } }
func withFrom(from string) rowOption          { return func(a *Attempt) { a.From = from } }
func withStarted(started time.Time) rowOption { return func(a *Attempt) { a.Started = started } }
func withProfile(profile string) rowOption    { return func(a *Attempt) { a.Profile = profile } }
func withDetail(detail string) rowOption      { return func(a *Attempt) { a.Detail = detail } }
func withCost(cost float64) rowOption         { return func(a *Attempt) { a.Cost = cost } }

// attemptRow also represents an attempt that has not yet ended.
func attemptRow(role string, opts ...rowOption) Attempt {
	a := Attempt{Role: role}
	for _, opt := range opts {
		opt(&a)
	}
	return a
}

func endedRow(role, outcome string, opts ...rowOption) Attempt {
	a := attemptRow(role, opts...)
	a.Outcome = outcome
	return a
}

func doneRow(role string, opts ...rowOption) Attempt {
	return endedRow(role, outcomeDone, opts...)
}

func failedRow(role, detail string, opts ...rowOption) Attempt {
	return endedRow(role, outcomeFailed, append([]rowOption{withDetail(detail)}, opts...)...)
}

func stoppedRow(role string, need Need, opts ...rowOption) Attempt {
	a := Attempt{Role: role}
	a.stop(need)
	for _, opt := range opts {
		opt(&a)
	}
	return a
}

func operatorStoppedRow(role string, opts ...rowOption) Attempt {
	return endedRow(role, outcomeStopped, opts...)
}

func reviewRow(role, verdict, head string, opts ...rowOption) Attempt {
	return endedRow(role, verdict, append([]rowOption{withHead(head)}, opts...)...)
}

func triageRow(decision Triage, opts ...rowOption) Attempt {
	a := doneRow(config.RoleTriager, opts...)
	a.Triage = &decision
	return a
}

func kindlingRow(outcome string, opts ...rowOption) Attempt {
	return endedRow(roleKindling, outcome, opts...)
}

func rebasedRow(from, head string, opts ...rowOption) Attempt {
	return kindlingRow(outcomeRebased, append([]rowOption{withFrom(from), withHead(head)}, opts...)...)
}

func implemented(head string, cost float64) Attempt {
	return impl(outcomeDone, head, cost)
}

func failedImpl(head string, cost float64) Attempt {
	return impl(outcomeFailed, head, cost)
}

func stoppedImpl(head string, cost float64) Attempt {
	return impl(outcomeStopped, head, cost)
}

func designDone(head string) Attempt {
	return designed(outcomeDone, head)
}

func fixDone(from, head string) Attempt {
	return fixed(outcomeDone, from, head)
}

// donePush records the outcome a checked push will settle to once it lands.
func donePush(start, end, attempt int) *pendingPush {
	return &pendingPush{Start: start, End: end, Attempt: attempt, Outcome: outcomeDone}
}
