package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Rejects filing drafts from under the diagnosis that suspended while filing,
// and restricted triage adopting an ordinary triager's run.
func TestRetires(t *testing.T) {
	saved := func(kind, purpose string) *issue.SuspendedJob {
		return &issue.SuspendedJob{Kind: kind, Attempts: []issue.SuspendedAttempt{{Attempt: ledger.Attempt{Purpose: purpose}}}}
	}
	spend := FixedStatement(ledger.CauseSpend, "spent")
	triage := FixedStatement(ledger.CauseTriage, "asked")
	for _, tt := range []struct {
		name  string
		saved *issue.SuspendedJob
		act   Action
		want  SavedWork
	}{
		{"nothing saved", nil, Action{Kind: ActMerge}, KeepSaved},
		{"merge", saved("review", ""), Action{Kind: ActMerge}, RetireSaved},
		{"continuing work", saved("implement", ""), Action{Kind: ActImplement}, KeepSaved},
		{"spend hold", saved("implement", ""), Action{Kind: ActEscalate, Statement: &spend}, RetireSaved},
		{"other hold", saved("implement", ""), Action{Kind: ActEscalate, Statement: &triage}, KeepSaved},
		{"filing under a diagnosis", saved("diagnosis", ""), Action{Kind: ActFileDrafts}, KeepSaved},
		{"filing under another run", saved("review", ""), Action{Kind: ActFileDrafts}, RetireSaved},
		{"restricted triage over an ordinary one", saved("triage", ""), Action{Kind: ActTriage, Restricted: true}, RetireAndRequeue},
		{"restricted triage over its own", saved("triage", ledger.PurposeCeilingTriage), Action{Kind: ActTriage, Restricted: true}, KeepSaved},
	} {
		if got := Retires(Facts{Snapshot: issue.Snapshot{Suspended: tt.saved}}, tt.act); got != tt.want {
			t.Errorf("%s: Retires = %d, want %d", tt.name, got, tt.want)
		}
	}
}
