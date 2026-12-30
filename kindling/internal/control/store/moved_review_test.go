package store_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Startup settles both checkpoints from an interrupted review. Counting them
// separately would exhaust the allowance after one crash.
func TestInterruptedCheckerLeavesOneReviewFailure(t *testing.T) {
	st := controltest.OpenStore(t, t.TempDir())
	for crash := range 2 {
		started := time.Now()
		controltest.Edit(t, st, 7, func(d *issue.Document) {
			for i, role := range []string{config.RoleReviewer, config.RoleChecker} {
				d.Running = append(d.Running, ledger.Attempt{Role: role, Head: "head", Started: started.Add(time.Duration(i) * time.Second)})
			}
		})

		controltest.RestartStore(t, st, "o/r", slog.New(slog.DiscardHandler))

		if n, _ := controltest.Load(t, st, 7).Ledger.TrailingHarnessFailures(); n != crash+1 {
			t.Fatalf("after %d crashes, counted %d failed reviews", crash+1, n)
		}
	}
}
