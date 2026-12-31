package spend_test

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
)

// Reject a fresh allowance on suspension, a double charge on adoption or
// completion, repricing existing usage, and dropping an abandoned checkpoint.
func TestIssueSpendCheckpoints(t *testing.T) {
	s := controltest.OpenStore(t, t.TempDir())
	restart := func() { controltest.RestartStore(t, s, "o/r", slog.New(slog.DiscardHandler)) }
	limits := decidetest.SpendLimits()
	start := time.Now()
	a := ledger.Attempt{Started: start, Role: config.RolePlanner, Purpose: "ordinary", Cost: 3}
	if err := spend.For(s, 7).Grant(a, limits, jobs.GrantFacts{}); err != nil {
		t.Fatal(err)
	}
	check := func(total, ceiling float64, risky bool) {
		t.Helper()
		d := controltest.Load(t, s, 7)
		if d.RecordedSpend() != total || d.Ledger.Ceiling == nil || *d.Ledger.Ceiling != (ledger.Ceiling{Dollars: ceiling, Risky: risky}) {
			t.Fatalf("spend = %v, ceiling = %+v, want %v and %v (risky: %t)", d.RecordedSpend(), d.Ledger.Ceiling, total, ceiling, risky)
		}
	}
	check(3, 5, false)
	if _, err := s.Update(7, func(d *issue.Document) bool {
		return d.Suspend([]time.Time{start}, issue.SuspendedJob{Kind: "plan"}, nil)
	}); err != nil {
		t.Fatal(err)
	}
	check(3, 5, false)
	restart()
	check(3, 5, false)
	var sj *issue.SuspendedJob
	_, err := s.Update(7, func(d *issue.Document) bool {
		sj = d.TakeSuspended(7, true)
		return sj != nil
	})
	if err != nil || sj == nil || sj.Attempts[0].Attempt.Purpose != "ordinary" {
		t.Fatalf("adopt = %+v, %v", sj, err)
	}
	check(3, 5, false)
	a.Cost = 7
	limits.RescopeAt.Ordinary = 100
	if err := spend.For(s, 7).Grant(a, limits, jobs.GrantFacts{Risky: true}); err != nil {
		t.Fatal(err)
	}
	check(7, 10, true)
	a.Outcome = ledger.OutcomeDone
	for range 2 {
		if _, err := s.Update(7, func(d *issue.Document) bool { return d.CompleteAttempt(7, a) }); err != nil {
			t.Fatal(err)
		}
	}
	check(7, 10, true)
	b := ledger.Attempt{Started: start.Add(time.Second), Role: config.RoleChecker, Purpose: "ordinary", Cost: 2}
	if err := spend.For(s, 7).Grant(b, limits, jobs.GrantFacts{Risky: true}); err != nil {
		t.Fatal(err)
	}
	check(9, 10, true)
	restart()
	check(9, 10, true)
	got := controltest.Load(t, s, 7).Ledger.Attempts[1]
	if got.Outcome != ledger.OutcomeAbandoned || !got.CostIncomplete || got.Cost != 2 || got.Purpose != "ordinary" {
		t.Fatalf("abandoned checkpoint = %+v", got)
	}
}

// A legacy binding can rise on the first risk mark. Price, ordinary settings,
// deferral and replan leave the allowance intact. The current risk still
// selects the cap enforced at the grant boundary.
func TestIssueSpendLegacyBindingAndRisk(t *testing.T) {
	s := controltest.OpenStore(t, t.TempDir())
	limits := decidetest.SpendLimits()
	controltest.Record(t, s, 7, decidetest.DoneRow(config.RolePlanner, decidetest.WithCost(3)), decidetest.DoneRow(config.RoleReviewer, decidetest.WithCost(18)))
	observed := func(risky bool) issue.Spend {
		t.Helper()
		got, err := spend.Observe(s, 7, controltest.Load(t, s, 7), limits, risky)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := observed(false); got.Outcome != issues.AtCap || got.Total != 21 || got.Ceiling != 5 {
		t.Fatalf("legacy spend = %+v", got)
	}
	limits.RescopeAt.Ordinary = 100
	limits.RescopeAt.Risky = 200
	controltest.Edit(t, s, 7, func(d *issue.Document) {
		d.Ledger.Attempts = append(d.Ledger.Attempts, decidetest.EndedRow(config.RoleTriager, ledger.OutcomeDeferred), decidetest.EndedRow(ledger.RoleKindling, ledger.OutcomeReplanned))
	})
	controltest.RestartStore(t, s, "o/r", slog.New(slog.DiscardHandler))
	if got := observed(false); got.Outcome != issues.AtCap || got.Total != 21 || got.Ceiling != 5 {
		t.Fatalf("legacy spend after settings change and replan = %+v", got)
	}
	if got := observed(true); got.Outcome != issues.BelowLimits || got.Cap != 40 || got.Ceiling != 200 || got.Total != 21 {
		t.Fatalf("changed risk spend = %+v", got)
	}
	if err := spend.For(s, 7).Grant(ledger.Attempt{Started: time.Now(), Role: config.RoleDiagnoser, Purpose: "diagnosis"}, limits, jobs.GrantFacts{Risky: true}); err != nil {
		t.Fatal(err)
	}
	if err := spend.For(s, 7).Grant(ledger.Attempt{Started: time.Now().Add(time.Second), Role: config.RoleChecker}, limits, jobs.GrantFacts{}); !errors.Is(err, jobs.ErrSpendCap) {
		t.Fatalf("grant above ordinary cap = %v", err)
	}
}
