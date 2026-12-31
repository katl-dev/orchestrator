package ledger

import (
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// DiagnosisSpent includes interrupted grants that cannot grant another diagnosis.
func (l Ledger) DiagnosisSpent() bool {
	d, _ := l.LastDiagnosis()
	return d != nil || l.RunsSinceRelease(config.RoleDiagnoser) != 0
}

// Diagnosed reports whether the ledger ends with a diagnosis to carry out.
func (l Ledger) Diagnosed() bool {
	last := l.Last()
	return last != nil && last.Role == config.RoleDiagnoser && last.Outcome == OutcomeDone && last.Triage != nil && last.Statement != nil && last.Triage.Action != DiagnosisScope && last.Triage.Action != DiagnosisContinue
}

// WithoutSpentDiagnosis drops a final diagnosis that reached a scope conclusion,
// decided nothing or could not be carried out. This exposes the original stop.
// The full ledger still counts the diagnosis and gives restricted triage the
// scope conclusion through ScopeDiagnosis.
func (l Ledger) WithoutSpentDiagnosis() Ledger {
	end := l.LastIndex()
	if end >= 0 && l.Attempts[end].Outcome == OutcomeRefused {
		end = Ledger{Attempts: l.Attempts[:end]}.LastIndex()
	} else if l.Diagnosed() {
		return l
	}
	if end >= 0 && l.Attempts[end].Role == config.RoleDiagnoser {
		l.Attempts = l.Attempts[:end]
	}
	return l
}

// LastDiagnosis returns the diagnosis since the last release, and why kindling
// refused it when it did.
func (l Ledger) LastDiagnosis() (diagnosis *Attempt, refused string) {
	attempts := l.SinceRelease()
	for i := len(attempts) - 1; i >= 0; i-- {
		if attempts[i].Role != config.RoleDiagnoser || !attempts[i].Class().Active(KindJudge) && attempts[i].CeilingDiagnosis == nil && attempts[i].Purpose != PurposeCeilingDiagnosis {
			continue
		}
		if i+1 < len(attempts) && attempts[i+1].Outcome == OutcomeRefused {
			refused = attempts[i+1].Detail
		}
		return &attempts[i], refused
	}
	return nil, ""
}

// AwaitsDiagnosedFix reports whether the issue last stopped for the blockers
// its diagnosis linked.
func (l Ledger) AwaitsDiagnosedFix() bool {
	grant := l.LastGrant()
	if grant == nil || grant.Outcome != OutcomeDeferred {
		return false
	}
	d, _ := l.LastDiagnosis()
	return d != nil && d.Outcome == OutcomeDone
}

// AwaitsDiagnosedReview keeps the recovery review pending through mechanical
// rebase attempts (even failed ones), risk judgments and architectural review
// of rewritten heads, and attempts on the same head or its rewrite in the same
// plan that produced no full review verdict. The harness failure limit still
// bounds retries.
func (l Ledger) AwaitsDiagnosedReview(head string, planStarted time.Time) bool {
	current := l.Current()
	for _, a := range current {
		if a.Class().OperatorStopped {
			continue
		}
		if a.Role == RoleKindling && a.Outcome == OutcomeRebased ||
			a.Role == config.RoleResolver || a.Role == config.RoleFixer ||
			a.Role == config.RoleRiskJudge && l.RebasedTo(a.Head) {
			continue
		}
		if (a.Head != head && !l.RewriteOf(head, a.Head)) || !a.PlanStarted.Equal(planStarted) {
			return false
		}
		// A resolver's rewrite may require renewed architectural evidence
		// before the correctness review can run.
		if (a.Role == config.RoleScout || a.Role == config.RoleArchitecture) && l.RebasedTo(a.Head) {
			continue
		}
		// A recheck decides nothing about the rejection and never ends the
		// recovery. A recheck without a matching carried review must not put
		// the stale rejection back in force.
		if a.Role == config.RoleRechecker && a.Class().Active(KindJudge) {
			continue
		}
		if (!Reviews(a.Role) && a.Role != config.RoleChecker) ||
			(!HarnessFailure(a.Outcome) && a.Outcome != OutcomeLowRisk) {
			return false
		}
	}
	// Inspect the grant before these attempts without changing the meaning
	// of LastGrant for blocker and rebuild observation.
	return (Ledger{Attempts: l.Attempts[:len(l.Attempts)-len(current)]}).AwaitsDiagnosedFix()
}
