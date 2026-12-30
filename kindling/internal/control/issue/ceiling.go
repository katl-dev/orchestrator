package issue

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
	DiagnosisScope          = "scope"
)

// The grant records the blocked step and evidence before diagnosis. A successful
// fault decision adds its cited identities, and unblock records the same
// information alongside the actual linked fix.
type CeilingDiagnosis struct {
	Blocked  string      `json:"blocked"`
	Cause    string      `json:"cause,omitempty"`
	Stop     time.Time   `json:"stop"`
	Crossed  time.Time   `json:"crossed,omitzero"`
	Role     string      `json:"role"`
	Head     string      `json:"head,omitempty"`
	Plan     time.Time   `json:"plan,omitzero"`
	Affected []time.Time `json:"affected,omitempty"`
}

// The restricted triage path consumes this conclusion; keep it separate from
// ordinary triage, which could grant another attempt on the unchanged scope.
func (l Ledger) ScopeDiagnosis() *Attempt {
	d, _ := l.LastDiagnosis()
	if d != nil && d.Purpose == PurposeCeilingDiagnosis && d.Outcome == OutcomeDone && d.Triage != nil && d.Triage.Action == DiagnosisScope {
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
