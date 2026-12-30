package control

import (
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func (f *fixture) markOrigin(o origin) {
	f.t.Helper()
	marker, err := encodeMarker(issue.KindOrigin, o)
	if err != nil {
		f.t.Fatal(err)
	}
	f.edit(func(st *ghState) { st.Issue.Body += "\n\n" + marker })
}

// A designer's draft gets ordinary triage, and the control loop carries out its
// decision; the issue it files is one generation further from the root.
func TestTriageDecidesForIssueKindlingFiled(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark origin
		want int
	}{
		{"designer draft", origin{For: 9, Key: "lease-format"}, 1},
		// A marker triage wrote before generations existed counts as the first.
		{"legacy triage filing", origin{For: 9, Started: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}, 2},
		{"recorded generation", origin{For: 9, Key: "triage-1", Generation: 1}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := replanFixture(t, []string{marshal(t, ledger.Triage{
				Action: ledger.TriageTask, Title: "Adapt the lease parser", Defect: issue.DefectNone,
				Reason:    "The source needs a lease parser that accepts typed needs.",
				Body:      formBody("Use the typed Need when parsing leases.", "the parser accepts leases with typed needs."),
				BlockedBy: []int{30},
			})})
			f.add(github.Issue{Number: 30, State: "open", Title: "Add the typed Need"})
			f.markOrigin(tc.mark)
			f.record(endedRow(config.RoleImplementer, "blocked", withDetail("The lease parser needs a separate change.")))

			f.replanStep(actTriage)
			f.replanStep(actUnblock)

			filed := f.created()
			if len(h.specs) != 1 || len(filed) != 1 || strings.Contains(h.specs[0].Brief, "Only `maintainer` may be returned") {
				t.Fatalf("calls %d, filed %d, want one ordinary triage that filed one issue", len(h.specs), len(filed))
			}
			got, err := f.s.originOf(filed[0])
			if err != nil || got == nil || got.Generation != tc.want {
				t.Errorf("origin of the filed issue = %+v (%v), want generation %d", got, err, tc.want)
			}
		})
	}
}

func TestOriginGeneration(t *testing.T) {
	for _, tc := range []struct {
		name string
		o    origin
		want int
	}{
		{"keyed draft", origin{For: 1, Key: "a-draft"}, 0},
		{"legacy triage filing", origin{For: 1, Started: time.Unix(5, 0)}, 1},
		{"recorded", origin{For: 1, Key: "triage-5", Generation: 2}, 2},
	} {
		if got := tc.o.generation(); got != tc.want {
			t.Errorf("%s: generation = %d, want %d", tc.name, got, tc.want)
		}
	}
}
