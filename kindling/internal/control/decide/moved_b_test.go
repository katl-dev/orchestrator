package decide

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// A prerequisite stop that names no issue has nothing to link, so triage
// decides it and is told why.
func TestDeriveUnnamedPrerequisite(t *testing.T) {
	stop := decidetest.StoppedRow(config.RolePlanner, decidetest.PrerequisiteNeed(), decidetest.WithDetail(""))
	o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{stop}}}}

	got := derive(o, decidetest.TriageLimits)

	if got.Kind != ActTriage || !strings.Contains(got.Reason, "named no prerequisite issue to link") {
		t.Fatalf("next = %v (%s), want triage told that nothing was named", got.Kind, got.Reason)
	}
}
