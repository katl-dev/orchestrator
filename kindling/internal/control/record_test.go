package control

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// A deferral that resets spending would let the author run twelve attempts
// after two blockers close. Spending stays in force until a release.
func TestDeferralsGrantAttemptsWithoutResettingSpend(t *testing.T) {
	for _, tc := range []struct {
		name         string
		deferrals    []ledger.Attempt
		openBlockers []int
		want         int
	}{
		{"two legacy deferrals", []ledger.Attempt{{Blocker: 9}, {Blocker: 10}}, nil, 8},
		{"open legacy blocker", []ledger.Attempt{{Blocker: 9}}, []int{9}, 4},
		{"some blockers are still open", []ledger.Attempt{{Blockers: []int{9, 10, 11}}}, []int{10}, 4},
		{"all blockers are closed", []ledger.Attempt{{Blockers: []int{9, 10, 11}}}, nil, 6},
		{"retry", []ledger.Attempt{attemptRow("")}, nil, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const base = 4
			role := config.RoleImplementer
			o := observed{Snapshot: issue.Snapshot{Plan: inForce}, blockedBy: tc.openBlockers}
			failed := endedRow(role, ledger.OutcomeChecksFailed)
			// A model that reports a need spends an attempt. An operator
			// stop below leaves the allowance intact.
			o.Ledger.Attempts = append(o.Ledger.Attempts, stoppedRow(role, ledger.Need{Kind: ledger.NeedPrerequisite}))
			for range base - 2 {
				o.Ledger.Attempts = append(o.Ledger.Attempts, failed)
			}
			for _, a := range tc.deferrals {
				a.Role, a.Outcome = ledger.RoleKindling, ledger.OutcomeDeferred
				o.Ledger.Attempts = append(o.Ledger.Attempts, a)
			}
			for spent := base - 1; spent < tc.want-1; spent++ {
				o.Ledger.Attempts = append(o.Ledger.Attempts, failed)
			}
			o.Ledger.Attempts = append(o.Ledger.Attempts, operatorStoppedRow(role))
			limits := config.Limits{Attempts: base}
			if act := authorStep(o, limits, nil, "try again"); act.kind != actImplement {
				t.Fatalf("after %d author attempts, got %s (%s), want another attempt", tc.want-1, act.kind, act.reason)
			}
			o.Ledger.Attempts = append(o.Ledger.Attempts, failed)
			if act := authorStep(o, limits, nil, "try again"); act.kind != actEscalate || act.statement.Cause != ledger.CauseBudget {
				t.Errorf("after %d author attempts, got %s (%s), want a budget escalation", tc.want, act.kind, act.reason)
			}
			o.Ledger.Attempts = append(o.Ledger.Attempts, kindlingRow(ledger.OutcomeReleased))
			if got := attemptAllowance(o.Ledger, role, base, nil); got != base || o.Ledger.SpentAttempts(role) != 0 {
				t.Errorf("release kept spent attempts or credits: allowance %d, spent %d", got, o.Ledger.SpentAttempts(role))
			}
		})
	}
}

// Completing an issue resets profile choice, while spending and history still
// belong to the same allowance. A release clears both spending and grants.
func TestCompletionPreservesAttemptsSinceRelease(t *testing.T) {
	const base = 4
	const role = config.RoleImplementer
	for _, legacy := range []bool{false, true} {
		name := "completion row"
		if legacy {
			name = "legacy closed met"
		}
		t.Run(name, func(t *testing.T) {
			l := ledger.Ledger{Attempts: []ledger.Attempt{
				planned(),
				{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blocker: 9},
				{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blocker: 10},
			}}
			for range 7 {
				l.Attempts = append(l.Attempts, endedRow(role, ledger.OutcomeChecksFailed, withCost(1)))
			}
			met := ledger.Attempt{Role: role, Outcome: ledger.OutcomeMet, Met: &ledger.MetEvidence{Closed: legacy}, Started: planStarted.Add(time.Minute)}
			l.Attempts = append(l.Attempts, met)
			if !legacy {
				l.Attempts = append(l.Attempts, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeCompleted, Completion: &ledger.Completion{Decision: met.Started}})
			}

			if got := l.SpentAttempts(role); got != 8 {
				t.Errorf("spent attempts = %d, want 8", got)
			}
			if got := attemptAllowance(l, role, base, nil); got != 8 {
				t.Errorf("allowance = %d, want 8", got)
			}
			if got := l.RecordedSpend(); got != 7 {
				t.Errorf("spend = %g, want 7", got)
			}
			if got := len(l.Current()); got != 0 {
				t.Errorf("current entries after completion = %d, want 0", got)
			}

			l.Attempts = append(l.Attempts, kindlingRow(ledger.OutcomeReleased))
			if got, spent := attemptAllowance(l, role, base, nil), l.SpentAttempts(role); got != base || spent != 0 {
				t.Errorf("after release, allowance = %d and spent = %d, want %d and 0", got, spent, base)
			}
		})
	}
}

func rewrittenRejectionLedger() ledger.Ledger {
	return ledger.Ledger{Attempts: []ledger.Attempt{
		implemented("h1", 1),
		reviewed(ledger.OutcomeChanges),
		doneRow(config.RoleResolver, withFrom("h1"), withHead("h2")),
		doneRow(config.RoleFixer, withFrom("h2"), withHead("h3")),
		reviewRow(config.RoleReviewer, ledger.OutcomeChanges, "h3"),
	}}
}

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

// A model reads issues and comments with kindling's markers removed. Rejects a
// render that passes a marker through, strips text around it, or strips an
// outsider's text instead of withholding it.
func TestRenderStripsMarkersAfterAdmission(t *testing.T) {
	marker, err := issue.EncodeMarker("origin", map[string]int{"for": 34})
	if err != nil {
		t.Fatal(err)
	}
	s := &Kindling{authors: []string{"maintainer"}}

	got, ok := s.Render("maintainer", "Done when it works.\n\n"+marker+"\n"+issue.KeyMarker(issue.KindPlan, "an-attempt")+"\n")
	if !ok || got != "Done when it works." {
		t.Errorf("render(maintainer) = %q, %t", got, ok)
	}
	if got, ok := s.Render("outsider", "text "+marker); ok {
		t.Errorf("render(outsider) = %q, admitted", got)
	}
}

func environmentNeed() ledger.Need {
	return ledger.Need{
		Kind: ledger.NeedEnvironment, Summary: "Two commands are missing",
		What: "Added them to the shell declaration.", Why: "The turn needs the shell reloaded.",
		Tools: []string{"bash", "kindling-test-tool"},
	}
}
