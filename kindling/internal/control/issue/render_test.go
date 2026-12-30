package issue

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Reject forwarding nit handovers, losing ordinary handovers before a nit,
// and writing a heading when every handover is excluded.
func TestWriteHandoversSkipsNits(t *testing.T) {
	delivery := ledger.Attempt{Role: config.RoleImplementer, Outcome: ledger.OutcomeDone}
	ordinary := ledger.Attempt{Role: config.RoleFixer, Outcome: ledger.OutcomeStopped, Need: &ledger.Need{Kind: ledger.NeedHandover, What: "ordinary handover"}}
	nit := ledger.Attempt{Role: config.RoleImplementer, Outcome: ledger.OutcomeStopped, Need: &ledger.Need{Kind: ledger.NeedHandover, What: "nit handover"}}
	nit.Nit = true

	t.Run("ordinary and nit", func(t *testing.T) {
		var brief strings.Builder
		WriteHandovers(&brief, ledger.Ledger{Attempts: []ledger.Attempt{delivery, ordinary, nit}}, config.RoleImplementer)
		if got := brief.String(); !strings.Contains(got, "ordinary handover") || strings.Contains(got, "nit handover") {
			t.Errorf("want only the ordinary handover, got %q", got)
		}
	})
	t.Run("nit only", func(t *testing.T) {
		var brief strings.Builder
		WriteHandovers(&brief, ledger.Ledger{Attempts: []ledger.Attempt{delivery, nit}}, config.RoleImplementer)
		if got := brief.String(); strings.Contains(got, "## Handovers") {
			t.Errorf("want no handovers heading, got %q", got)
		}
	})
}
