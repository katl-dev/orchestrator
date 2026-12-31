package spend

import (
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
)

// Even a risky setting below the bound ordinary ceiling uses up the raise.
func TestIssueSpendRiskMarkCannotLowerCeiling(t *testing.T) {
	s := store.New(t.TempDir())
	if _, _, err := s.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open("o/r"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	policy := issues.DefaultIssueLimits()
	limits := config.Limits{RescopeAt: policy.RescopeAt, SpendCap: policy.SpendCap}

	a := ledger.Attempt{Started: time.Now(), Role: config.RolePlanner, Purpose: "ordinary"}
	if err := For(s, 7).Grant(a, limits, jobs.GrantFacts{}); err != nil {
		t.Fatal(err)
	}
	limits.RescopeAt.Risky = 4
	if err := For(s, 7).Grant(a, limits, jobs.GrantFacts{Risky: true}); err != nil {
		t.Fatal(err)
	}

	d, err := s.Load(7)
	if err != nil {
		t.Fatal(err)
	}
	if ceiling := d.Ledger.Ceiling; ceiling == nil || !ceiling.Risky || ceiling.Dollars != 5 {
		t.Fatalf("ceiling after mark with lower risky setting = %+v", ceiling)
	}
}
