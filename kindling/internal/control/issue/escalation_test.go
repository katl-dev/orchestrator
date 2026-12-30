package issue

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

func TestLedgerShowsNoProse(t *testing.T) {
	body := RenderLedger(Ledger{Attempts: []Attempt{
		stoppedRow(config.RoleImplementer, Need{Kind: NeedPrerequisite, Summary: "a long question", What: "a long question"}),
		{Role: "kindling", Outcome: OutcomeEscalated, Statement: &Statement{URL: "https://gh.test/c/1"}},
	}})
	table, _, _ := strings.Cut(body, "<!--")
	if strings.Contains(table, "a long question") || !strings.Contains(table, "| escalated | [statement](https://gh.test/c/1) |") {
		t.Errorf("table:\n%s", table)
	}
}
