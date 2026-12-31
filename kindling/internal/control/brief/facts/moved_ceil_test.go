package facts_test

import (
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief/facts"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Rejects losing the typed need to a diagnosis or an earlier refusal,
// repeating it, and hiding the diagnosis from History while looking up the stop.
func TestCeilingStopKeepsOriginalNeed(t *testing.T) {
	need := ledger.Need{Kind: ledger.NeedSplit, Summary: "Extract the parser", What: "The parser stands alone.", Why: "It merges first.", State: "Use it in the queue."}
	at := time.Now().Add(-time.Hour)
	stopped := ledger.Attempt{Role: config.RolePlanner, Outcome: ledger.OutcomeStopped, Need: &need, Started: at}
	diagnosis := ledger.Attempt{
		Role:             config.RoleDiagnoser,
		Outcome:          ledger.OutcomeDone,
		Purpose:          ledger.PurposeCeilingDiagnosis,
		Detail:           "scope: Two outcomes",
		CeilingDiagnosis: &ledger.CeilingDiagnosis{},
		Triage:           &ledger.Triage{Action: ledger.DiagnosisScope},
		Started:          at.Add(3 * time.Minute),
	}
	triage := ledger.Attempt{Role: config.RoleTriager, Outcome: ledger.OutcomeDone, Triage: &ledger.Triage{Action: ledger.TriageExisting, Issue: 9}, Started: at.Add(time.Minute)}
	refusal := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeRefused, Detail: "#9 is not an open issue", Started: at.Add(2 * time.Minute)}
	for _, tc := range []struct {
		name     string
		attempts []ledger.Attempt
	}{
		{"after a diagnosis", []ledger.Attempt{stopped, diagnosis}},
		{"after a refused triage", []ledger.Attempt{stopped, triage, refusal, diagnosis}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := brief.New("")

			(&facts.Facts{}).WriteStop(b, issue.Snapshot{Ledger: ledger.Ledger{Attempts: tc.attempts}})

			b.Task("t")
			text, _ := b.Turn()
			for _, want := range []string{need.What, need.Why, "**Remains.** " + need.State} {
				if !strings.Contains(text, want) {
					t.Errorf("brief omits %q:\n%s", want, text)
				}
			}
			if count := strings.Count(text, "**Need.** split"); count != 1 {
				t.Errorf("got %d split needs, want one", count)
			}
			_, history, found := strings.Cut(text, "## History")
			if !found || !strings.Contains(history, "scope: Two outcomes") {
				t.Errorf("history omits the diagnosis:\n%s", text)
			}
		})
	}
}
