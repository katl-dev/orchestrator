package control

import (
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func (f *fixture) markOrigin(o issue.Origin) {
	f.t.Helper()
	marker, err := issue.EncodeMarker(issue.KindOrigin, o)
	if err != nil {
		f.t.Fatal(err)
	}
	f.edit(func(st *githubtest.State) { st.Issue.Body += "\n\n" + marker })
}

// A designer's draft gets ordinary triage, and the control loop carries out its
// decision; the issue it files is one generation further from the root.
func TestTriageDecidesForIssueKindlingFiled(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark issue.Origin
		want int
	}{
		{"designer draft", issue.Origin{For: 9, Key: "lease-format"}, 1},
		// A marker triage wrote before generations existed counts as the first.
		{"legacy triage filing", issue.Origin{For: 9, Started: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}, 2},
		{"recorded generation", issue.Origin{For: 9, Key: "triage-1", Generation: 1}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := replanFixture(t, []string{marshal(t, ledger.Triage{
				Action: ledger.TriageTask, Title: "Adapt the lease parser", Defect: issue.DefectNone,
				Reason:    "The source needs a lease parser that accepts typed needs.",
				Body:      filingtest.FormBody("Use the typed Need when parsing leases.", "the parser accepts leases with typed needs."),
				BlockedBy: []int{30},
			})})
			f.add(github.Issue{Number: 30, State: "open", Title: "Add the typed Need"})
			f.markOrigin(tc.mark)
			f.record(decidetest.EndedRow(config.RoleImplementer, "blocked", decidetest.WithDetail("The lease parser needs a separate change.")))

			f.replanStep(decide.ActTriage)
			f.replanStep(decide.ActUnblock)

			filed := f.created()
			if len(h.specs) != 1 || len(filed) != 1 || strings.Contains(h.specs[0].Brief, "Only `maintainer` may be returned") {
				t.Fatalf("calls %d, filed %d, want one ordinary triage that filed one issue", len(h.specs), len(filed))
			}
			got, err := issue.OriginOf(filed[0], f.s.id.trusts)
			if err != nil || got == nil || got.Generation != tc.want {
				t.Errorf("origin of the filed issue = %+v (%v), want generation %d", got, err, tc.want)
			}
		})
	}
}
