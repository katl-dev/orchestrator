package brief_test

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Reject forwarding nit handovers, losing ordinary handovers before a nit,
// and writing a heading when every handover is excluded.
func TestHandoversSkipsNits(t *testing.T) {
	delivery := ledger.Attempt{Role: config.RoleImplementer, Outcome: ledger.OutcomeDone}
	ordinary := ledger.Attempt{Role: config.RoleFixer, Outcome: ledger.OutcomeStopped, Need: &ledger.Need{Kind: ledger.NeedHandover, What: "ordinary handover"}}
	nit := ledger.Attempt{Role: config.RoleImplementer, Outcome: ledger.OutcomeStopped, Need: &ledger.Need{Kind: ledger.NeedHandover, What: "nit handover"}}
	nit.Nit = true

	t.Run("ordinary and nit", func(t *testing.T) {
		b := brief.New("")
		b.Handovers(ledger.Ledger{Attempts: []ledger.Attempt{delivery, ordinary, nit}}, config.RoleImplementer)
		if got, _ := b.Turn(); !strings.Contains(got, "ordinary handover") || strings.Contains(got, "nit handover") {
			t.Errorf("want only the ordinary handover, got %q", got)
		}
	})
	t.Run("nit only", func(t *testing.T) {
		b := brief.New("")
		b.Handovers(ledger.Ledger{Attempts: []ledger.Attempt{delivery, nit}}, config.RoleImplementer)
		if got, _ := b.Turn(); strings.Contains(got, "## Handovers") {
			t.Errorf("want no handovers heading, got %q", got)
		}
	})
}

// The implementer's brief carries the plan once it is posted. Rejects a brief
// that omits the plan or invents one when there is none.
func TestPlan(t *testing.T) {
	b := brief.New("")
	b.Plan(&issue.Plan{Text: "  Change package x.  "})
	if got, _ := b.Turn(); !strings.Contains(got, "## Plan\n\nChange package x.\n") {
		t.Errorf("brief lacks the plan: %q", got)
	}

	b = brief.New("")
	b.Plan(nil)
	if got, _ := b.Turn(); got != "# Task\n" {
		t.Errorf("brief without a plan holds %q", got)
	}
}
