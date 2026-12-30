package issue

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func TestLedgerShowsNoProse(t *testing.T) {
	body := RenderLedger(ledger.Ledger{Attempts: []ledger.Attempt{
		{Role: config.RoleImplementer, Outcome: ledger.OutcomeStopped, Detail: "a long question", Need: &ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "a long question", What: "a long question"}},
		{Role: "kindling", Outcome: ledger.OutcomeEscalated, Statement: &ledger.Statement{URL: "https://gh.test/c/1"}},
	}})
	table, _, _ := strings.Cut(body, "<!--")
	if strings.Contains(table, "a long question") || !strings.Contains(table, "| escalated | [statement](https://gh.test/c/1) |") {
		t.Errorf("table:\n%s", table)
	}
}
