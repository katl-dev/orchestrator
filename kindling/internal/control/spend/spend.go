// Package spend owns an issue's spend allowance: what is recorded against its
// ceiling and cap, when the ceiling is bound or raised, and the grant of each
// launch against them. What the loop does with an issue at a limit, and which
// issues carry a risk mark, are not its decisions.
//
// It never imports control.
package spend

import (
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/answers"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

var (
	errRequirementCeiling = errors.New("the Requirement judge needs spend below the issue ceiling")
	errRequirementGrant   = errors.New("the author stop no longer has a Requirement judge grant")
)

// documents is where the issue documents are kept. Update makes its read, the
// edit and the write one atomic change.
type documents interface {
	Load(n int) (issue.Document, error)
	Edit(n int, edit func(*issue.Document)) error
	Update(n int, edit func(*issue.Document) bool) (bool, error)
}

func dollarsForRisk(d issues.DollarsByRisk, risky bool) float64 {
	if risky {
		return d.Risky
	}
	return d.Ordinary
}

// Of is the recorded spend of d against the allowances that apply to it.
func Of(d issue.Document, limits config.Limits, risky bool) issue.Spend {
	ceiling := dollarsForRisk(limits.RescopeAt, risky)
	if d.Ledger.Ceiling != nil {
		ceiling = d.Ledger.Ceiling.Dollars
	}
	total, cap := d.RecordedSpend(), dollarsForRisk(limits.SpendCap, risky)
	return issue.Spend{Total: total, Ceiling: ceiling, Cap: cap, Outcome: issues.AssessSpend(total, ceiling, cap)}
}

func admitsAttempt(d issue.Document, started time.Time, limits config.Limits, risky bool) bool {
	return d.HasRunning(started) || Of(d, limits, risky).Outcome != issues.AtCap
}

// bindCeiling records the initial allowance or its one transition to risky.
// Once recorded, the risky class makes repeated marks a no-op.
func bindCeiling(d *issue.Document, limits config.Limits, risky bool) bool {
	ceiling := d.Ledger.Ceiling
	if ceiling == nil {
		d.Ledger.Ceiling = &ledger.Ceiling{Dollars: dollarsForRisk(limits.RescopeAt, risky), Risky: risky}
		return true
	}
	if risky && !ceiling.Risky {
		ceiling.Dollars = max(ceiling.Dollars, limits.RescopeAt.Risky)
		ceiling.Risky = true
		return true
	}
	return false
}

// Observe is Of for doc, issue n's document, after binding what an observation
// must. An existing unbound ledger gets its ceiling on the first observation.
// An empty allowance is bound only when the first grant is checkpointed. The
// first risk mark is persisted before deriving the next action.
func Observe(docs documents, n int, doc issue.Document, limits config.Limits, risky bool) (issue.Spend, error) {
	ceiling := doc.Ledger.Ceiling
	legacy := ceiling == nil && (len(doc.Running) > 0 || doc.Suspended != nil ||
		slices.ContainsFunc(doc.Ledger.SinceRelease(), func(a ledger.Attempt) bool {
			return a.Role != ledger.RoleKindling && !a.FailedPreparation()
		}))
	if legacy || (ceiling != nil && risky && !ceiling.Risky) {
		// A repeat finds the ceiling bound and writes nothing.
		_, err := docs.Update(n, func(d *issue.Document) bool {
			changed := bindCeiling(d, limits, risky)
			doc = *d
			return changed
		})
		if err != nil {
			return issue.Spend{}, err
		}
	}
	return Of(doc, limits, risky), nil
}

// Launches keeps the launches of one issue in its document.
type Launches struct {
	docs     documents
	n        int
	delivery *issue.Snapshot
}

// For is the launch ledger of issue n.
func For(docs documents, n int) Launches {
	return Launches{docs: docs, n: n}
}

// WithDelivery supplies the observed inputs for independently admitting each
// new grant in a job, including its checker or rebase repair.
func (l Launches) WithDelivery(o issue.Snapshot) Launches {
	l.delivery = &o
	return l
}

// Admit refuses with jobs.ErrSpendCap a launch that may not be made.
func (l Launches) Admit(started time.Time, limits config.Limits, risky bool) error {
	doc, err := l.docs.Load(l.n)
	if err != nil {
		return err
	}
	if !admitsAttempt(doc, started, limits, risky) {
		return jobs.ErrSpendCap
	}
	return nil
}

// Grant binds the first Grant and its checkpoint in one store write. Later
// launches of this identity are part of the existing bounded attempt. A
// different attempt in the same job must pass admission again.
func (l Launches) Grant(a ledger.Attempt, limits config.Limits, facts jobs.GrantFacts) error {
	risky := facts.Risky
	var denied error
	_, err := l.docs.Update(l.n, func(d *issue.Document) bool {
		bindCeiling(d, limits, risky)
		if a.DeliveryGrant != nil {
			if slices.ContainsFunc(d.Ledger.Attempts, func(prior ledger.Attempt) bool { return prior.Started.Equal(a.Started) }) {
				denied = issue.ErrDeliveryReobserve
				return false
			}
			for _, prior := range d.Running {
				if prior.Started.Equal(a.Started) && (prior.DeliveryGrant == nil || *prior.DeliveryGrant != *a.DeliveryGrant) {
					denied = issue.ErrDeliveryReobserve
					return false
				}
			}
		}
		if !admitsAttempt(*d, a.Started, limits, risky) {
			denied = jobs.ErrSpendCap
			return false
		}
		if !d.HasRunning(a.Started) && l.delivery != nil {
			current := Of(*d, limits, risky)
			if facts.Blocked && a.DeliveryGrant != nil && current.Outcome == issues.AtCeiling {
				denied = issue.ErrDeliveryReobserve
				return false
			}
			if denied = l.checkDelivery(*d, a, current); denied != nil {
				return false
			}
		}
		if a.Role == config.RoleDiagnoser && !d.HasRunning(a.Started) &&
			(d.Ledger.DiagnosisSpent() || slices.ContainsFunc(d.Running, func(prior ledger.Attempt) bool { return prior.Role == config.RoleDiagnoser }) ||
				a.CeilingDiagnosis != nil && a.CeilingDiagnosis.Early && Of(*d, limits, risky).Outcome == issues.AtCeiling) {
			denied = issue.ErrDiagnosisReobserve
			return false
		}
		if a.Role == config.RoleRequirementJudge && !d.HasRunning(a.Started) {
			stop := d.Ledger.Last()
			if a.Requirement == nil || !answers.LocalRequirementStop(stop) || !stop.Started.Equal(a.Requirement.Stop) ||
				d.Ledger.RequirementGrantSpent() || slices.ContainsFunc(d.Running, func(prior ledger.Attempt) bool {
				return prior.Role == config.RoleRequirementJudge
			}) {
				denied = errRequirementGrant
				return false
			}
			if Of(*d, limits, risky).Outcome == issues.AtCeiling {
				denied = errRequirementCeiling
				return false
			}
		}
		d.Checkpoint(a)
		return true
	})
	if denied != nil {
		return denied
	}
	return err
}

// Holds reports whether a launch of the attempt may be stored. A document that
// cannot be read cannot rule the launch out.
func (l Launches) Holds(started time.Time) bool {
	doc, err := l.docs.Load(l.n)
	return err != nil || doc.HasRunning(started)
}

// Save replaces the checkpoint with the same attempt identity, so later
// harness turns update the same entry even after a reload.
func (l Launches) Save(a ledger.Attempt, _ json.RawMessage) error {
	return l.docs.Edit(l.n, func(d *issue.Document) { d.Checkpoint(a) })
}
