package control

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

const legacyLedgerDocument = `{"ledger":{"attempts":[{
		"role":"implementer","profile":"one/a/low","session":"s1","outcome":"done",
		"cost":12.5,"started":"2026-12-06T00:00:00Z",
		"session_usage":[{"model":"m","input":90,"output":4,"cache_read":5,"cache_write":6}]
	}]}}`

// A legacy row has a baseline and a charge, but no attempt token or rate
// snapshot. Rewriting it must preserve that distinction.
func TestLegacyLedgerKeepsChargeAndBaseline(t *testing.T) {
	f := newFixture(t)
	f.initStore()
	f.writeRawDocument(7, legacyLedgerDocument)
	f.reopenStore()

	l := f.document().Ledger
	wantBaseline := []agent.Usage{{Model: "m", Input: 90, Output: 4, CacheRead: 5, CacheWrite: 6}}
	if got := l.SessionBaseline("s1"); !slices.Equal(got, wantBaseline) {
		t.Fatalf("baseline = %+v, want %+v", got, wantBaseline)
	}

	body := issue.RenderLedger(l)
	if !strings.Contains(body, "| No recorded rates | $12.50 |") || !strings.Contains(body, "Total recorded spend: $12.50") {
		t.Errorf("rewritten ledger missing legacy charge or rates indication:\n%s", body)
	}
	f.seed(func(doc *issue.Document) { doc.Ledger = l })

	type rawLedger struct {
		Attempts []map[string]json.RawMessage
	}
	var raw struct {
		Ledger rawLedger
	}
	data, _ := f.rawDocument(7)
	if err := json.Unmarshal(data, &raw); err != nil || len(raw.Ledger.Attempts) != 1 {
		t.Fatalf("rewritten ledger = %+v, err = %v", raw, err)
	}
	if _, present := raw.Ledger.Attempts[0]["usage"]; present {
		t.Errorf("legacy row acquired a usage field: %s", raw.Ledger.Attempts[0]["usage"])
	}
	if string(raw.Ledger.Attempts[0]["cost_unverified"]) != "true" {
		t.Errorf("legacy row lost its cost uncertainty: %s", data)
	}
	rewritten := f.document().Ledger
	if !slices.Equal(rewritten.SessionBaseline("s1"), wantBaseline) || rewritten.TotalSpend() != 12.5 {
		t.Errorf("rewritten ledger = %+v", rewritten)
	}
}

func environmentNeed() ledger.Need {
	return ledger.Need{
		Kind: ledger.NeedEnvironment, Summary: "Two commands are missing",
		What: "Added them to the shell declaration.", Why: "The turn needs the shell reloaded.",
		Tools: []string{"bash", "kindling-test-tool"},
	}
}
