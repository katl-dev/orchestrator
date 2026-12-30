package decide

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// A deferral that resets spending would let the author run twelve attempts
// after two blockers close. Spending stays in force until a release.
func TestDeferralsGrantAttemptsWithoutResettingSpend(t *testing.T) {
	for _, tc := range []struct {
		name         string
		deferrals    []ledger.Attempt
		openBlockers []int
		want         int
	}{
		{"two legacy deferrals", []ledger.Attempt{{Blocker: 9}, {Blocker: 10}}, nil, 8},
		{"open legacy blocker", []ledger.Attempt{{Blocker: 9}}, []int{9}, 4},
		{"some blockers are still open", []ledger.Attempt{{Blockers: []int{9, 10, 11}}}, []int{10}, 4},
		{"all blockers are closed", []ledger.Attempt{{Blockers: []int{9, 10, 11}}}, nil, 6},
		{"retry", []ledger.Attempt{decidetest.AttemptRow("")}, nil, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const base = 4
			role := config.RoleImplementer
			o := Facts{Snapshot: issue.Snapshot{Plan: decidetest.InForce}, BlockedBy: tc.openBlockers}
			failed := decidetest.EndedRow(role, ledger.OutcomeChecksFailed)
			// A model that reports a need spends an attempt. An operator
			// stop below leaves the allowance intact.
			o.Ledger.Attempts = append(o.Ledger.Attempts, decidetest.StoppedRow(role, ledger.Need{Kind: ledger.NeedPrerequisite}))
			for range base - 2 {
				o.Ledger.Attempts = append(o.Ledger.Attempts, failed)
			}
			for _, a := range tc.deferrals {
				a.Role, a.Outcome = ledger.RoleKindling, ledger.OutcomeDeferred
				o.Ledger.Attempts = append(o.Ledger.Attempts, a)
			}
			for spent := base - 1; spent < tc.want-1; spent++ {
				o.Ledger.Attempts = append(o.Ledger.Attempts, failed)
			}
			o.Ledger.Attempts = append(o.Ledger.Attempts, decidetest.OperatorStoppedRow(role))
			limits := config.Limits{Attempts: base}
			if act := authorStep(o, limits, nil, "try again"); act.Kind != ActImplement {
				t.Fatalf("after %d author attempts, got %s (%s), want another attempt", tc.want-1, act.Kind, act.Reason)
			}
			o.Ledger.Attempts = append(o.Ledger.Attempts, failed)
			if act := authorStep(o, limits, nil, "try again"); act.Kind != ActEscalate || act.Statement.Cause != ledger.CauseBudget {
				t.Errorf("after %d author attempts, got %s (%s), want a budget escalation", tc.want, act.Kind, act.Reason)
			}
			o.Ledger.Attempts = append(o.Ledger.Attempts, decidetest.KindlingRow(ledger.OutcomeReleased))
			if got := AttemptAllowance(o.Ledger, role, base, nil); got != base || o.Ledger.SpentAttempts(role) != 0 {
				t.Errorf("release kept spent attempts or credits: allowance %d, spent %d", got, o.Ledger.SpentAttempts(role))
			}
		})
	}
}

// Completing an issue resets profile choice, while spending and history still
// belong to the same allowance. A release clears both spending and grants.
func TestCompletionPreservesAttemptsSinceRelease(t *testing.T) {
	const base = 4
	const role = config.RoleImplementer
	for _, legacy := range []bool{false, true} {
		name := "completion row"
		if legacy {
			name = "legacy closed met"
		}
		t.Run(name, func(t *testing.T) {
			l := ledger.Ledger{Attempts: []ledger.Attempt{
				decidetest.Planned(),
				{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blocker: 9},
				{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blocker: 10},
			}}
			for range 7 {
				l.Attempts = append(l.Attempts, decidetest.EndedRow(role, ledger.OutcomeChecksFailed, decidetest.WithCost(1)))
			}
			met := ledger.Attempt{Role: role, Outcome: ledger.OutcomeMet, Met: &ledger.MetEvidence{Closed: legacy}, Started: decidetest.PlanStarted.Add(time.Minute)}
			l.Attempts = append(l.Attempts, met)
			if !legacy {
				l.Attempts = append(l.Attempts, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeCompleted, Completion: &ledger.Completion{Decision: met.Started}})
			}

			if got := l.SpentAttempts(role); got != 8 {
				t.Errorf("spent attempts = %d, want 8", got)
			}
			if got := AttemptAllowance(l, role, base, nil); got != 8 {
				t.Errorf("allowance = %d, want 8", got)
			}
			if got := l.RecordedSpend(); got != 7 {
				t.Errorf("spend = %g, want 7", got)
			}
			if got := len(l.Current()); got != 0 {
				t.Errorf("current entries after completion = %d, want 0", got)
			}

			l.Attempts = append(l.Attempts, decidetest.KindlingRow(ledger.OutcomeReleased))
			if got, spent := AttemptAllowance(l, role, base, nil), l.SpentAttempts(role); got != base || spent != 0 {
				t.Errorf("after release, allowance = %d and spent = %d, want %d and 0", got, spent, base)
			}
		})
	}
}
