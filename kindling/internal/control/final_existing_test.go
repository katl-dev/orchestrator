package control

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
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
				Action: ledger.TriageExisting, BlockedBy: []int{30}, Reason: "Issue #30 supplies the parser.",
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

// Checking for cycles before releasing the stale dependant rejects a valid link.
func TestFinalExistingReleasesBeforeCycleCheck(t *testing.T) {
	f, _ := replanFixture(t, []string{marshal(t, ledger.Triage{
		Action: ledger.TriageExisting, BlockedBy: []int{43}, ReleaseDependants: []int{51},
		Reason: "Issue #51 no longer needs the source. The source needs #43.",
	})})
	f.markOrigin(issue.Origin{For: 9, Key: "parser", Generation: decide.MaxTriageGeneration})
	f.add(github.Issue{Number: 43})
	f.add(github.Issue{Number: 51})
	f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{43: {51}, 51: {7}} })
	f.record(finalLinkStop())

	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActUnblock)
	requireFinalLinkWait(t, f, 43)
	if edges := f.state().Edges; len(edges[51]) != 0 || !slices.Equal(edges[43], []int{51}) {
		t.Errorf("dependencies = %v, want #51 released from #7 and #43 still waiting on #51", edges)
	}
}

// Re-triaging a refused final decision can loop forever, including on restart.
// Refused ordinary decisions still need to reach the triager again.
func TestFinalExistingRefusalStopsTriage(t *testing.T) {
	for _, tc := range []struct {
		name           string
		final, restart bool
	}{
		{name: "final", final: true},
		{name: "final after restart", final: true, restart: true},
		{name: "ordinary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := replanFixture(t, []string{
				marshal(t, ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{39}, Reason: "Use the parser in #39."}),
				marshal(t, ledger.Triage{Action: ledger.TriageRetry, Reason: "The parser has landed."}),
			})
			if tc.final {
				f.s.config().Limits.Triages = 0
			}
			f.add(github.Issue{Number: 39, State: "closed"})
			stop := finalLinkStop()
			f.record(stop)

			f.replanStep(decide.ActTriage)
			f.replanStep(decide.ActUnblock)
			const refused = "#39 is not an open issue"
			last := f.document().Ledger.Last()
			if last.Outcome != ledger.OutcomeRefused || !strings.Contains(last.Detail, refused) {
				t.Fatalf("last attempt = %+v, want refusal for a closed issue", last)
			}
			if tc.restart {
				f.restartReplan()
			}
			if tc.final {
				if got := f.document().Ledger.FinalLinks(); got != 1 {
					t.Errorf("final links = %d, want the refused decision to count", got)
				}
				requireFinalLinkHold(t, f, "Kindling could not carry out the previous decision (existing): "+refused, stop.Need.Summary)
				f.restartReplan()
				f.replanStep(decide.ActNone)
				if len(h.specs) != 1 || len(f.statements()) != 1 {
					t.Fatalf("calls = %d, statements = %v, want one triage and one statement", len(h.specs), f.statements())
				}
			} else {
				f.replanStep(decide.ActTriage)
				if len(h.specs) != 2 || f.document().Ledger.Last().Final {
					t.Fatalf("calls = %d, ledger = %s, want a second ordinary triage", len(h.specs), f.outcomes())
				}
				briefHas(t, h.specs[1].Brief, []string{refused}, nil)
			}
		})
	}
}

// Applying either valid filing result would extend a chain from final triage.
func TestFinalTriageCannotFile(t *testing.T) {
	for _, action := range []string{ledger.TriageTask, ledger.TriageSplit} {
		t.Run(action, func(t *testing.T) {
			f, h := replanFixture(t, []string{marshal(t, ledger.Triage{
				Action: action, Title: "Extract the lease parser", Defect: issue.DefectNone,
				Body: filingtest.FormBody("Read lease files.", "malformed leases are rejected."), Reason: "The lease parser must land first.",
				Guidance: "Use the extracted parser.",
			})})
			f.markOrigin(issue.Origin{For: 9, Key: "parser", Generation: decide.MaxTriageGeneration})
			f.record(finalLinkStop())

			f.replanStep(decide.ActTriage)
			requireFinalLinkHold(t, f, "The final triage returned "+action)
			if len(h.specs) != 1 {
				t.Errorf("calls = %d, want one final triage", len(h.specs))
			}
		})
	}
}

// Reject an unbounded cap, an in-memory count, and counting mechanical links
// as triage decisions. A release must renew the final links.
func TestFinalExistingCap(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		prior                  int
		release, restart, hold bool
	}{
		{name: "fourth is allowed with a mechanical link in the ledger", prior: 3},
		{name: "fifth is refused", prior: 4, hold: true},
		{name: "fifth is refused after restart", prior: 4, hold: true, restart: true},
		{name: "allowed after release", prior: 4, release: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision := ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{30}, Reason: "Issue #30 supplies the parser."}
			f, h := replanFixture(t, []string{marshal(t, decision)})
			f.markOrigin(issue.Origin{For: 9, Key: "parser", Generation: decide.MaxTriageGeneration})
			f.add(github.Issue{Number: 29, State: "closed"})
			f.add(github.Issue{Number: 30})
			var history []ledger.Attempt
			for range tc.prior {
				history = append(history,
					decidetest.TriageRow(decision, func(a *ledger.Attempt) { a.Final = true }),
					decidetest.KindlingRow(ledger.OutcomeDeferred),
				)
			}
			history = append(history, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{29}})
			if tc.release {
				history = append(history, decidetest.KindlingRow(ledger.OutcomeReleased))
			}
			f.record(append(history, finalLinkStop())...)
			if tc.restart {
				f.restartReplan()
			}
			f.replanStep(decide.ActTriage)
			if len(h.specs) != 1 {
				t.Fatalf("calls = %d, want one final triage", len(h.specs))
			}
			if !tc.hold {
				briefHas(t, h.specs[0].Brief, []string{"Return `existing`", "return `maintainer`"}, []string{"Only `maintainer`"})
				f.replanStep(decide.ActUnblock)
				requireFinalLinkWait(t, f, 30)
			} else {
				briefHas(t, h.specs[0].Brief, []string{"Only `maintainer` may be returned"}, []string{"Return `existing`"})
				if tc.restart {
					f.restartReplan()
				}
				requireFinalLinkHold(t, f, "The final triage returned existing after 4 final links")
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

func requireFinalLinkHold(t *testing.T, f *fixture, details ...string) {
	t.Helper()
	f.replanStep(decide.ActEscalate)
	f.replanStep(decide.ActNone)
	statements := f.statements()
	assertHeld(t, f)
	if len(statements) != 1 ||
		f.writes(postPrerequisite) != 0 || len(f.created()) != 0 {
		t.Fatalf("labels = %v, statements = %v, writes = %v, want Action needed without linking or filing",
			f.labels(), statements, f.state().Writes)
	}
	for _, detail := range details {
		if !strings.Contains(statements[0], detail) {
			t.Errorf("statement %q is missing %q", statements[0], detail)
		}
	}
}
