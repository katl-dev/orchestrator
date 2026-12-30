package ledger

import (
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// Deliberate duplication: kindling/internal/control/builders_test.go and
// author/builders_test.go build these same ledger rows. A test support package is worth it if a third package
// needs them.

func impl(outcome, head string, cost float64) Attempt {
	return Attempt{Role: config.RoleImplementer, Profile: "claude/sonnet/medium", Outcome: outcome, Head: head, Cost: cost}
}

func reviewed(verdict string) Attempt {
	return Attempt{Role: config.RoleReviewer, Profile: "codex/sol/medium", Outcome: verdict, Head: "h1"}
}

var planStarted = time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)

func planned() Attempt {
	return Attempt{Role: config.RolePlanner, Profile: "claude/opus/high", Outcome: OutcomeDone, Started: planStarted}
}

type rowOption func(*Attempt)

func withHead(head string) rowOption          { return func(a *Attempt) { a.Head = head } }
func withFrom(from string) rowOption          { return func(a *Attempt) { a.From = from } }
func withStarted(started time.Time) rowOption { return func(a *Attempt) { a.Started = started } }

func withProfile(profile string) rowOption { return func(a *Attempt) { a.Profile = profile } }

func withDetail(detail string) rowOption { return func(a *Attempt) { a.Detail = detail } }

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
	return endedRow(role, OutcomeDone, opts...)
}

func failedRow(role, detail string, opts ...rowOption) Attempt {
	return endedRow(role, OutcomeFailed, append([]rowOption{withDetail(detail)}, opts...)...)
}

func operatorStoppedRow(role string, opts ...rowOption) Attempt {
	return endedRow(role, OutcomeStopped, opts...)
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
	return endedRow(RoleKindling, outcome, opts...)
}

func rebasedRow(from, head string, opts ...rowOption) Attempt {
	return kindlingRow(OutcomeRebased, append([]rowOption{withFrom(from), withHead(head)}, opts...)...)
}

func implemented(head string, cost float64) Attempt {
	return impl(OutcomeDone, head, cost)
}

func rewrittenRejectionLedger() Ledger {
	return Ledger{Attempts: []Attempt{
		implemented("h1", 1),
		reviewed(OutcomeChanges),
		doneRow(config.RoleResolver, withFrom("h1"), withHead("h2")),
		doneRow(config.RoleFixer, withFrom("h2"), withHead("h3")),
		reviewRow(config.RoleReviewer, OutcomeChanges, "h3"),
	}}
}

var blockedNeed = &Need{
	Kind: NeedPrerequisite, Summary: "Blocked by #30, #31: both change the queue",
	What: "The queue needs the typed Need.", Why: "The planner cannot change two issues' code.",
}

// stoppedBy is the ledger after role stopped with need, was held and released.
func stoppedBy(role string, need *Need) []Attempt {
	stop := Attempt{Role: role}
	stop.Stop(*need)
	return []Attempt{
		stop,
		triageRow(Triage{Action: TriageMaintainer}),
		kindlingRow(OutcomeEscalated),
		kindlingRow(OutcomeReleased),
	}
}

func verdict(outcome, head string) Attempt {
	return reviewRow(config.RoleRiskJudge, outcome, head)
}
