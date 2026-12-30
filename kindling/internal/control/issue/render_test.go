package issue

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// Reject forwarding nit handovers, losing ordinary handovers before a nit,
// and writing a heading when every handover is excluded.
func TestWriteHandoversSkipsNits(t *testing.T) {
	delivery := doneRow(config.RoleImplementer)
	ordinary := stoppedRow(config.RoleFixer, Need{Kind: NeedHandover, What: "ordinary handover"})
	nit := stoppedRow(config.RoleImplementer, Need{Kind: NeedHandover, What: "nit handover"})
	nit.Nit = true

	t.Run("ordinary and nit", func(t *testing.T) {
		var brief strings.Builder
		WriteHandovers(&brief, Ledger{Attempts: []Attempt{delivery, ordinary, nit}}, config.RoleImplementer)
		if got := brief.String(); !strings.Contains(got, "ordinary handover") || strings.Contains(got, "nit handover") {
			t.Errorf("want only the ordinary handover, got %q", got)
		}
	})
	t.Run("nit only", func(t *testing.T) {
		var brief strings.Builder
		WriteHandovers(&brief, Ledger{Attempts: []Attempt{delivery, nit}}, config.RoleImplementer)
		if got := brief.String(); strings.Contains(got, "## Handovers") {
			t.Errorf("want no handovers heading, got %q", got)
		}
	})
}
