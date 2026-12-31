package control

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func finalLinkStop() ledger.Attempt {
	need := decidetest.PrerequisiteNeed()
	return decidetest.StoppedRow(config.RolePlanner, need, decidetest.WithDetail(""))
}

// Raising the ordinary allowance cannot satisfy the generation-bound case.
// Both cases must record a final triage and wait on its prerequisite.
func TestFinalExistingLinksAtTriageBounds(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
	}{
		{"allowance", "spent its ordinary triage allowance"},
		{"generation", "ends a chain of issues that triage filed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := replanFixture(t, []string{marshal(t, ledger.Triage{
				Action:    ledger.TriageExisting,
				BlockedBy: []int{30},
				Reason:    "Issue #30 supplies the parser.",
			})})
			f.add(github.Issue{Number: 30})
			var history []ledger.Attempt
			if tc.name == "allowance" {
				for range f.s.config().Limits.Triages {
					history = append(history, decidetest.FailedRow(config.RoleTriager, ""))
				}
			} else {
				f.markOrigin(issue.Origin{For: 9, Key: "parser", Generation: decide.MaxTriageGeneration})
			}
			f.record(append(history, finalLinkStop())...)
			before := f.document().Ledger.Triages()

			f.replanStep(decide.ActTriage)
			ledger := f.document().Ledger
			if len(h.specs) != 1 || ledger.Last().Role != config.RoleTriager || !ledger.Last().Final {
				t.Fatalf("calls = %d, ledger = %s, want one final triage", len(h.specs), f.outcomes())
			}
			briefHas(t, h.specs[0].Brief, []string{tc.reason, "Return `existing`", "return `maintainer`"}, []string{"task"})
			f.replanStep(decide.ActUnblock)
			requireFinalLinkWait(t, f, 30)
			if got := f.document().Ledger.Triages(); got != before+1 {
				t.Errorf("triage count = %d, want %d after one run", got, before+1)
			}
		})
	}
}

func requireFinalLinkWait(t *testing.T, f *fixture, blocker int) {
	t.Helper()
	requireNext(t, f, decide.ActWait)
	st := f.state()
	assertNotHeld(t, f)
	if !slices.Equal(st.Edges[7], []int{blocker}) || f.document().Ledger.Last().Outcome != ledger.OutcomeDeferred || len(f.created()) != 0 {
		t.Fatalf("dependencies = %v, labels = %v, ledger = %s, filed = %v, want to wait on #%d",
			st.Edges, f.labels(), f.outcomes(), f.created(), blocker)
	}
}
