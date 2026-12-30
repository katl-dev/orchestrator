package control

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

var (
	errSpendCap           = errors.New("issue spend cap reached")
	errRequirementCeiling = errors.New("the Requirement judge needs spend below the issue ceiling")
	errRequirementGrant   = errors.New("the author stop no longer has a Requirement judge grant")
)

type issueSpend struct {
	total, ceiling, cap float64
	risky               bool
	outcome             issues.SpendOutcome
}

func dollarsForRisk(d issues.DollarsByRisk, risky bool) float64 {
	if risky {
		return d.Risky
	}
	return d.Ordinary
}

func documentSpend(d issue.Document, limits config.Limits, risky bool) issueSpend {
	ceiling := dollarsForRisk(limits.RescopeAt, risky)
	if d.Ledger.Ceiling != nil {
		ceiling = d.Ledger.Ceiling.Dollars
	}
	total, cap := d.RecordedSpend(), dollarsForRisk(limits.SpendCap, risky)
	return issueSpend{total: total, ceiling: ceiling, cap: cap, risky: risky, outcome: issues.AssessSpend(total, ceiling, cap)}
}

func admitsAttempt(d issue.Document, started time.Time, limits config.Limits, risky bool) bool {
	return d.HasRunning(started) || documentSpend(d, limits, risky).outcome != issues.AtCap
}

// bindCeiling records the initial allowance or its one transition to risky.
// Once recorded, the risky class makes repeated marks a no-op.
func bindCeiling(d *issue.Document, limits config.Limits, risky bool) bool {
	ceiling := d.Ledger.Ceiling
	if ceiling == nil {
		d.Ledger.Ceiling = &issue.Ceiling{Dollars: dollarsForRisk(limits.RescopeAt, risky), Risky: risky}
		return true
	}
	if risky && !ceiling.Risky {
		ceiling.Dollars = max(ceiling.Dollars, limits.RescopeAt.Risky)
		ceiling.Risky = true
		return true
	}
	return false
}

// An existing unbound ledger gets its ceiling on the first observation. An
// empty allowance is bound only when the first grant is checkpointed.
// The first risk mark is persisted before deriving the next action.
func (s *issueStore) observeSpend(n int, doc issue.Document, limits config.Limits, risky bool) (issueSpend, error) {
	ceiling := doc.Ledger.Ceiling
	legacy := ceiling == nil && (len(doc.Running) > 0 || doc.Suspended != nil ||
		slices.ContainsFunc(doc.Ledger.SinceRelease(), func(a issue.Attempt) bool {
			return a.Role != issue.RoleKindling && !a.FailedPreparation()
		}))
	if legacy || (ceiling != nil && risky && !ceiling.Risky) {
		_, err := s.update(n, func(d *issue.Document) bool {
			changed := bindCeiling(d, limits, risky)
			doc = *d
			return changed
		})
		if err != nil {
			return issueSpend{}, err
		}
	}
	return documentSpend(doc, limits, risky), nil
}

// grantRunning binds the first grant and its checkpoint in one store write.
// Later launches of this identity are part of the existing bounded attempt.
// A different attempt in the same job must pass admission again.
func (s *issueStore) grantRunning(n int, a issue.Attempt, limits config.Limits, risky bool) error {
	var denied error
	_, err := s.update(n, func(d *issue.Document) bool {
		if !admitsAttempt(*d, a.Started, limits, risky) {
			denied = errSpendCap
			return false
		}
		if a.Role == config.RoleRequirementJudge && !d.HasRunning(a.Started) {
			stop := d.Ledger.Last()
			if a.Requirement == nil || !localRequirementStop(stop) || !stop.Started.Equal(a.Requirement.Stop) ||
				d.Ledger.RequirementGrantSpent() || slices.ContainsFunc(d.Running, func(prior issue.Attempt) bool {
				return prior.Role == config.RoleRequirementJudge
			}) {
				denied = errRequirementGrant
				return false
			}
			if documentSpend(*d, limits, risky).outcome == issues.AtCeiling {
				denied = errRequirementCeiling
				return false
			}
		}
		bindCeiling(d, limits, risky)
		d.Checkpoint(a)
		return true
	})
	if denied != nil {
		return denied
	}
	return err
}

func (sp issueSpend) hold() action {
	reason := fmt.Sprintf("recorded issue spend $%.2f has reached the $%.2f cap (fixed ceiling $%.2f)", sp.total, sp.cap, sp.ceiling)
	return escalation(issue.CauseSpend, reason, reason)
}

func attemptPurpose(a issue.Attempt) string {
	switch {
	case a.Role == config.RoleRequirementJudge:
		return config.RoleRequirementJudge
	case a.Role == config.RoleDiagnoser:
		return "diagnosis"
	case !a.ClosureFor.IsZero():
		return "closure-assessment"
	case a.Final && a.Role == config.RoleTriager:
		return "final-triage"
	default:
		return "ordinary"
	}
}
