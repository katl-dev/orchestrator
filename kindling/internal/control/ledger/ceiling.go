package ledger

import (
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

const (
	PurposeCeilingDiagnosis = "ceiling-diagnosis"
	PurposeCeilingTriage    = "ceiling-triage"
	PurposeCeilingClosure   = "ceiling-closure"
	PurposeCeilingRemainder = "ceiling-remainder"
	PurposeCeilingRecovery  = "ceiling-recovery"
	DiagnosisContinue       = "continue"
	DiagnosisSeter          = "seter"
	ScopeDivide             = "divide"
	DiagnosisScope          = "scope"
)

// The grant records the blocked step and evidence before diagnosis. A successful
// fault decision adds its cited identities, and unblock records the same
// information alongside the actual linked fix.
type CeilingDiagnosis struct {
	Blocked       string         `json:"blocked"`
	Cause         string         `json:"cause,omitempty"`
	Stop          time.Time      `json:"stop"`
	Crossed       time.Time      `json:"crossed,omitzero"`
	Role          string         `json:"role"`
	Head          string         `json:"head,omitempty"`
	Plan          time.Time      `json:"plan,omitzero"`
	Affected      []time.Time    `json:"affected,omitempty"`
	Early         bool           `json:"early,omitempty"`
	Scope         *ScopeEvidence `json:"scope,omitempty"`
	ScopeVerdict  string         `json:"scope_verdict,omitempty"`
	ScopeReason   string         `json:"scope_reason,omitempty"`
	ScopeOutcomes []string       `json:"scope_outcomes,omitempty"`
	ScopeFindings []string       `json:"scope_findings,omitempty"`
	Component     string         `json:"component,omitempty"`
}

// The restricted triage path consumes this conclusion; keep it separate from
// ordinary triage, which could grant another attempt on the unchanged scope.
func (l Ledger) ScopeDiagnosis() *Attempt {
	d, _ := l.LastDiagnosis()
	if d != nil && (d.Purpose == PurposeCeilingDiagnosis || d.CeilingDiagnosis != nil) && d.Outcome == OutcomeDone && d.Triage != nil && d.Triage.Action == DiagnosisScope {
		return d
	}
	return nil
}

// CeilingFault returns the applied diagnosis and the replacement grants
// after it. Unlike the ordinary deferral allowance, the fault is retained
// through later deliveries until release.
func (l Ledger) CeilingFault() (*Attempt, []Attempt) {
	attempts := l.SinceRelease()
	for i, a := range slices.Backward(attempts) {
		if a.Outcome == OutcomeDeferred && a.CeilingDiagnosis != nil {
			return &attempts[i], attempts[i+1:]
		}
	}
	return nil, nil
}

func (d *CeilingDiagnosis) IncludeReview(l Ledger) {
	if d.Role != config.RoleReviewer {
		return
	}
	for _, a := range slices.Backward(l.SinceRelease()) {
		if a.Started.After(d.Stop) || !Reviews(a.Role) || a.Head != d.Head {
			continue
		}
		if !slices.ContainsFunc(d.Affected, a.Started.Equal) {
			d.Affected = append(d.Affected, a.Started)
		}
		return
	}
}

type Ceiling struct {
	Dollars float64 `json:"dollars"`
	Risky   bool    `json:"risky"`
}

func (l Ledger) CeilingTriage() *Attempt {
	for _, a := range l.SinceRelease() {
		if a.Role == config.RoleTriager && a.Purpose == PurposeCeilingTriage {
			return &a
		}
	}
	return nil
}

func (l Ledger) CeilingRemainder() *Attempt {
	for _, a := range slices.Backward(l.SinceRelease()) {
		if a.Replan != nil && a.Purpose == PurposeCeilingTriage {
			return &a
		}
	}
	return nil
}

// An external hold may interrupt applying a split. Its release cannot
// abandon the already recorded decision or give its writes a new key.
// Grouping a full epic is part of applying the split, not a later decision.
func (l Ledger) PendingCeilingSplit() *Attempt {
	for i := l.LastIndex(); i >= 0; i = l.LastIndex() {
		a := l.Attempts[i]
		switch a.Outcome {
		case OutcomeReleased, OutcomeRaised, OutcomeEscalated:
			l.Attempts = l.Attempts[:i]
			continue
		}
		if a.Role == config.RoleTriager && a.Purpose == PurposeCeilingTriage &&
			a.Outcome == OutcomeDone && a.Triage != nil && a.Triage.Action == TriageSplit {
			return &a
		}
		break
	}
	return nil
}

func (l Ledger) RemainderRuns(role string) int {
	completion := l.CeilingRemainder()
	if completion == nil {
		return 0
	}
	count := 0
	for _, a := range slices.Backward(l.SinceRelease()) {
		if a.Started.Equal(completion.Started) {
			break
		}
		if Authored(a, role) {
			count++
		}
	}
	return count
}
