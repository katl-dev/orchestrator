package decide

import (
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

const ceilDiagnosedFix = "The running build contains the diagnosed fix from #41."

// ceilRecovery is an issue at its ceiling with an open pull request at head,
// whose diagnosed role was stopped on h0 and whose fix is installed. rows are
// what followed the deferral on the diagnosis.
func ceilRecovery(role, head string, rows ...ledger.Attempt) Facts {
	at := decidetest.PlanStarted
	deferral := decidetest.KindlingRow(ledger.OutcomeDeferred, decidetest.WithStarted(at))
	deferral.Blockers = []int{41}
	deferral.CeilingDiagnosis = &ledger.CeilingDiagnosis{Role: role, Head: "h0", Stop: at, Affected: []time.Time{at}}
	attempts := []ledger.Attempt{deferral}
	for i, a := range rows {
		a.Started = at.Add(time.Duration(i+1) * time.Second)
		attempts = append(attempts, a)
	}
	return Facts{Snapshot: issue.Snapshot{
		Issue:  decidetest.OpenIssue(),
		PR:     githubtest.OpenPR(head, false),
		Author: config.RoleImplementer,
		Ledger: ledger.Ledger{Attempts: attempts},
		Spend:  issue.Spend{Outcome: issues.AtCeiling},
	}}
}

func ceilGrant(role, outcome string) ledger.Attempt {
	a := decidetest.EndedRow(role, outcome)
	a.Purpose = ledger.PurposeCeilingRecovery
	return a
}

func ceilWantHold(t *testing.T, got Action, wants ...string) {
	t.Helper()
	if got.Kind != ActEscalate || got.Statement == nil {
		t.Fatalf("action = %s (%s), want a hold", got.Kind, got.Reason)
	}
	for _, want := range wants {
		if !strings.Contains(got.Statement.Blocks, want) {
			t.Errorf("hold blocks %q, want %q", got.Statement.Blocks, want)
		}
	}
}

// Rejects accepting a head the diagnosed step was never rebased to: a foreign
// push, a nit edit of the stopped head, or the commit between a rebase and its
// repair, which was never pushed.
func TestCeilingRecoveryHoldsUndeliveredHead(t *testing.T) {
	nit := decidetest.Fixed(ledger.OutcomeDone, "h0", "h2")
	nit.Nit = true
	resolved := decidetest.DoneRow(config.RoleResolver, decidetest.WithFrom("h0"), decidetest.WithHead("mid"))
	for _, tc := range []struct {
		name, head string
		rows       []ledger.Attempt
	}{
		{name: "foreign push", head: "h2"},
		{name: "foreign push after a rebase", head: "h2", rows: []ledger.Attempt{decidetest.RebasedRow("h0", "h1")}},
		{name: "nit edit without a rebase", head: "h2", rows: []ledger.Attempt{nit}},
		{name: "resolved conflict", head: "mid", rows: []ledger.Attempt{resolved, decidetest.FixDone("mid", "h1")}},
		{name: "clean rebase", head: "mid", rows: []ledger.Attempt{decidetest.RebasedRow("h0", "mid"), decidetest.FixDone("mid", "h1")}},
		{
			name: "after a delivered rebase",
			head: "mid",
			rows: []ledger.Attempt{
				decidetest.RebasedRow("h0", "d1"),
				decidetest.RebasedRow("d1", "mid"),
				decidetest.FixDone("mid", "h1"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := ceilRecovery(config.RoleImplementer, tc.head, tc.rows...)

			got := ceilingAction(o, Action{Kind: ActEscalate, Statement: &ledger.Statement{}}, decidetest.SpendLimits())

			ceilWantHold(t, got, "The interrupted head or plan changed before recovery.", ceilDiagnosedFix)
		})
	}
}

// Rejects holding the delivered head of a rebase, or the nit edit made of it,
// and spending the replacement on the steps that follow.
func TestCeilingRecoveryPassesRebasedHead(t *testing.T) {
	nit := decidetest.Fixed(ledger.OutcomeDone, "h1", "h2")
	nit.Nit = true
	rebased := decidetest.RebasedRow("h0", "h1")
	for _, tc := range []struct {
		name, head string
		rows       []ledger.Attempt
		next       ActionKind
	}{
		{"waiting for CI", "h1", []ledger.Attempt{rebased, decidetest.FixDone("mid", "h1")}, ActWait},
		{"review", "h1", []ledger.Attempt{rebased}, ActReview},
		{"restoring a nit edit", "h2", []ledger.Attempt{rebased, nit}, ActRestoreNits},
		{"merging a nit edit", "h2", []ledger.Attempt{rebased, nit}, ActMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			act := Action{Kind: tc.next, Reason: "next"}

			got := ceilingAction(ceilRecovery(config.RoleImplementer, tc.head, tc.rows...), act, decidetest.SpendLimits())

			if got != act {
				t.Errorf("action = %s (%s), want %s unchanged", got.Kind, got.Reason, tc.next)
			}
		})
	}
}

// Rejects granting the diagnosed role's replacement twice or to another role,
// counting mechanical turns as the replacement, and losing it to a rebase that
// hands the work to its author.
func TestCeilingRecoveryReplacementGrant(t *testing.T) {
	mechanical := []ledger.Attempt{
		decidetest.DoneRow(config.RoleResolver, decidetest.WithFrom("h0"), decidetest.WithHead("mid")),
		decidetest.FixDone("mid", "h0"),
	}
	gaveUp := decidetest.EndedRow(config.RoleResolver, ledger.OutcomeFailed, decidetest.WithFrom("h0"), decidetest.WithHead("h0"))
	failedRepair := []ledger.Attempt{
		decidetest.DoneRow(config.RoleResolver, decidetest.WithFrom("old"), decidetest.WithHead("h0")),
		decidetest.EndedRow(config.RoleFixer, ledger.OutcomeChecksFailed, decidetest.WithFrom("h0")),
	}
	done := []ledger.Attempt{ceilGrant(config.RoleImplementer, ledger.OutcomeDone)}
	const spent = "The replacement step has already been granted."
	const needsAuthor = "The rebase before recovery failed and needs the author."
	for _, tc := range []struct {
		name, role string
		rows       []ledger.Attempt
		act        Action
		replaces   bool
		holds      []string // nil leaves the action standing
	}{
		{name: "author", role: config.RoleImplementer, act: Action{Kind: ActImplement}, replaces: true},
		{name: "author after mechanical turns", role: config.RoleImplementer, rows: mechanical, act: Action{Kind: ActImplement}, replaces: true},
		{name: "planner", role: config.RolePlanner, act: Action{Kind: ActPlan}, replaces: true},
		{name: "ordinary rebase first", role: config.RoleImplementer, act: Action{Kind: ActRebase}},
		{name: "author takes the conflict", role: config.RoleImplementer, rows: []ledger.Attempt{gaveUp}, act: Action{Kind: ActRebase, Escalated: true}, replaces: true},
		{
			name:  "reviewer's fault, conflict needs the author",
			role:  config.RoleReviewer,
			rows:  []ledger.Attempt{gaveUp},
			act:   Action{Kind: ActRebase, Escalated: true},
			holds: []string{needsAuthor, config.RoleReviewer},
		},
		{
			name:  "reviewer's fault, repair failed",
			role:  config.RoleReviewer,
			rows:  failedRepair,
			act:   Action{Kind: ActFix, Reason: "CI failed on h0"},
			holds: []string{needsAuthor, config.RoleReviewer, "CI failed on h0"},
		},
		{
			name:  "another role's step",
			role:  config.RolePlanner,
			act:   Action{Kind: ActImplement, Reason: "no change yet"},
			holds: []string{"The diagnosed fault does not explain the next step: no change yet"},
		},
		{name: "after the replacement", role: config.RoleImplementer, rows: done, act: Action{Kind: ActImplement}},
		{name: "triage after the replacement", role: config.RoleImplementer, rows: done, act: Action{Kind: ActTriage}, holds: []string{spent}},
		{name: "a second plan", role: config.RolePlanner, rows: []ledger.Attempt{ceilGrant(config.RolePlanner, ledger.OutcomeDone)}, act: Action{Kind: ActPlan}, holds: []string{spent}},
		{
			name:  "failed replacement",
			role:  config.RoleImplementer,
			rows:  []ledger.Attempt{ceilGrant(config.RoleImplementer, ledger.OutcomeFailed)},
			act:   Action{Kind: ActImplement},
			holds: []string{"The replacement step failed."},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := ceilRecovery(tc.role, "h0", tc.rows...)

			got := ceilingAction(o, tc.act, decidetest.SpendLimits())

			if tc.holds != nil {
				ceilWantHold(t, got, append(tc.holds, ceilDiagnosedFix)...)
				return
			}
			want := tc.act
			want.Recovery = tc.replaces
			if got != want {
				t.Errorf("action = %+v, want %+v", got, want)
			}
		})
	}
}

// Rejects granting the replacement before the fix is delivered and running.
func TestCeilingRecoveryWaitsForTheFix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Facts)
		reason string
	}{
		{"blocker open", func(o *Facts) { o.BlockedBy = []int{41} }, "#41"},
		{"build behind", func(o *Facts) { o.NeedsBuild = &RebuildNeed{Blocker: 41} }, "#41"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := ceilRecovery(config.RoleImplementer, "h0")
			tc.change(&o)

			got := ceilingAction(o, Action{Kind: ActImplement}, decidetest.SpendLimits())

			if got.Kind != ActWait || !strings.Contains(got.Reason, tc.reason) {
				t.Errorf("action = %s (%s), want a wait on %s", got.Kind, got.Reason, tc.reason)
			}
		})
	}
}

// Rejects promoting a deferral that an ordinary triage made, or one made on
// another head, into a diagnosed fault of the recorded diagnosis.
func TestCeilingLegacyFault(t *testing.T) {
	at := decidetest.PlanStarted
	stop := decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("h1"), decidetest.WithStarted(at))
	diagnosis := ledger.Attempt{
		Role:      config.RoleDiagnoser,
		Outcome:   ledger.OutcomeDone,
		Started:   at.Add(time.Second),
		Statement: &ledger.Statement{Cause: ledger.CauseBudget, Blocks: "Reviews did not converge"},
		Triage:    &ledger.Triage{Action: ledger.TriageExisting, Reason: "The cap promotes follow-ups", BlockedBy: []int{41}},
	}
	triaged := decidetest.TriageRow(*diagnosis.Triage, decidetest.WithStarted(at.Add(2*time.Second)))
	deferral := decidetest.KindlingRow(ledger.OutcomeDeferred, decidetest.WithStarted(at.Add(3*time.Second)))
	deferral.Blockers = []int{41}
	for _, tc := range []struct {
		name, head string
		rows       []ledger.Attempt
		found      bool
	}{
		{"its own deferral", "h1", []ledger.Attempt{stop, diagnosis, deferral}, true},
		{"an ordinary triage's deferral", "h1", []ledger.Attempt{stop, diagnosis, triaged, deferral}, false},
		{"another head", "h2", []ledger.Attempt{stop, diagnosis, deferral}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR(tc.head, false), Ledger: ledger.Ledger{Attempts: tc.rows}}}

			grant, fault := o.LegacyCeilingFault()

			if (grant != nil && fault != nil) != tc.found {
				t.Fatalf("grant = %+v, fault = %+v, want found %t", grant, fault, tc.found)
			}
			if tc.found && (fault.Role != config.RoleImplementer || !fault.Stop.Equal(at) || fault.Cause != diagnosis.Triage.Reason) {
				t.Errorf("fault = %+v", fault)
			}
		})
	}
}

// Rejects charging a diagnosis below the ceiling, buying a second one, and
// leaving out why none runs.
func TestCeilingDiagnosisAllowance(t *testing.T) {
	o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}}
	act := Action{Kind: ActPlan, Reason: "no plan yet"}
	if got := ceilingAction(o, act, decidetest.SpendLimits()); got != act {
		t.Errorf("below the ceiling: %+v, want %+v", got, act)
	}

	o.Spend.Outcome = issues.AtCeiling
	o.Ledger.Attempts = []ledger.Attempt{decidetest.FailedRow(config.RoleDiagnoser, "No decision")}
	ceilWantHold(t, ceilingAction(o, act, decidetest.SpendLimits()), "The diagnosis allowance is spent.")

	o.Ledger.Attempts = nil
	c := ruled(decidetest.SpendLimits())
	c.Rules.NoDiagnoser = true
	gated := c.gate(o, c.ceilingAction(o, act, decidetest.SpendLimits()))
	ceilWantHold(t, gated, "The diagnoser is disabled.")
}

// Rejects offering a split to the restricted triage once filing is exhausted.
func TestCeilingRestrictedTriageFiling(t *testing.T) {
	scope := ledger.Attempt{
		Role:             config.RoleDiagnoser,
		Outcome:          ledger.OutcomeDone,
		Purpose:          ledger.PurposeCeilingDiagnosis,
		CeilingDiagnosis: &ledger.CeilingDiagnosis{},
		Triage:           &ledger.Triage{Action: ledger.DiagnosisScope, Reason: "Two outcomes"},
	}
	for _, tc := range []struct {
		name       string
		generation int
		triages    int
		filing     bool
	}{
		{name: "with an allowance", triages: 1, filing: true},
		{name: "no filing", triages: 0},
		{name: "generation", triages: 1, generation: MaxTriageGeneration},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Generation: tc.generation, Spend: issue.Spend{Outcome: issues.AtCeiling}}}
			o.Ledger.Attempts = []ledger.Attempt{scope}
			limits := decidetest.SpendLimits()
			limits.Triages = tc.triages

			got := ceilingAction(o, Action{Kind: ActImplement}, limits)

			if got.Kind != ActTriage || !got.Restricted || decidetest.TriageOf(got.Job).AllowFiling != tc.filing {
				t.Errorf("action = %+v, want a restricted triage with filing %t", got, tc.filing)
			}
		})
	}
}

// Rejects a second triage at the ceiling, and a hold that loses either the
// decision or why it could not be carried out.
func TestCeilingSpentTriageHold(t *testing.T) {
	o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Spend: issue.Spend{Outcome: issues.AtCeiling}}}
	decision := decidetest.TriageRow(ledger.Triage{Action: ledger.TriageSplit}, decidetest.WithDetail("split: Two outcomes"))
	decision.Purpose = ledger.PurposeCeilingTriage
	refusal := decidetest.KindlingRow(ledger.OutcomeRefused, decidetest.WithDetail("The source scope changed."))
	o.Ledger.Attempts = []ledger.Attempt{decision, refusal}

	got := ceilingAction(o, Action{Kind: ActImplement}, decidetest.SpendLimits())

	ceilWantHold(t, got, "The restricted triage is spent. split: Two outcomes", "Kindling could not carry it out: The source scope changed.")
}

// Rejects a split that disposes of a pull request the merge queue holds.
func TestCeilingSplitWaitsForMergeQueue(t *testing.T) {
	o := Facts{
		Snapshot:   issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("h1", false), Spend: issue.Spend{Outcome: issues.AtCeiling}},
		MergeQueue: github.MergeQueueState{Queued: true},
	}

	got := ceilingAction(o, Action{Kind: ActUnblock}, decidetest.SpendLimits())

	if got.Kind != ActWait {
		t.Errorf("action = %s (%s), want a queue wait", got.Kind, got.Reason)
	}
}

// Rejects triaging again after the closure assessment found the issue stands.
func TestCeilingClosureThatStandsHolds(t *testing.T) {
	at := decidetest.PlanStarted
	decision := decidetest.TriageRow(ledger.Triage{Action: ledger.TriageClose}, decidetest.WithStarted(at))
	decision.Purpose = ledger.PurposeCeilingTriage
	assessment := decidetest.EndedRow(config.RoleDesigner, issue.ClosureStands, decidetest.WithStarted(at.Add(time.Second)), decidetest.WithDetail("The issue still needs work."))
	assessment.ClosureFor, assessment.Purpose = at, ledger.PurposeCeilingClosure
	o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Spend: issue.Spend{Outcome: issues.AtCeiling}}}
	o.Ledger.Attempts = []ledger.Attempt{decision, assessment}

	got := ceilingAction(o, Action{Kind: ActTriage}, decidetest.SpendLimits())

	ceilWantHold(t, got, "The closure assessment found that the issue stands. The issue still needs work.")

	o.Ledger.Attempts = []ledger.Attempt{decision}
	due := Action{Kind: ActAssessClosure}
	if got := ceilingAction(o, due, decidetest.SpendLimits()); got != due {
		t.Errorf("assessment due: %+v, want it to run without a diagnosis", got)
	}
}

// ceilRemainder is an issue rewritten by a ceiling split whose part #8 has
// closed completed, with rows following the split.
func ceilRemainder(rows ...ledger.Attempt) Facts {
	ghIssue := decidetest.OpenIssue()
	ghIssue.Body = issue.ReplacementBody(ghIssue, "The smaller scope.")
	at := decidetest.PlanStarted
	decision := ledger.Attempt{
		Started:      at,
		Triage:       &ledger.Triage{Action: ledger.TriageSplit, ReplacementBody: "The smaller scope.", MovedOutcome: "leases are rejected."},
		TriageTarget: &ledger.TriageTarget{ReplacementScope: issue.ClosureScope(ghIssue)},
	}
	completion := decidetest.KindlingRow(ledger.OutcomeReplanned, decidetest.WithStarted(at.Add(time.Second)))
	completion.Purpose = ledger.PurposeCeilingTriage
	completion.Replan = &ledger.ReplanCompletion{TriageStarted: at, SplitPart: 8}
	attempts := []ledger.Attempt{completion}
	for i, a := range rows {
		a.Started = at.Add(time.Duration(i+2) * time.Second)
		attempts = append(attempts, a)
	}
	return Facts{
		Snapshot:      issue.Snapshot{Issue: ghIssue, Author: config.RoleImplementer, Replan: &decision, Ledger: ledger.Ledger{Attempts: attempts}},
		RemainderPart: github.Issue{Number: 8, State: "closed", StateReason: "completed"},
	}
}

// Rejects delivering a remainder before its part has, on a plan that keeps the
// moved outcome, or past its one plan and two author grants. Mechanical repairs
// are not author grants.
func TestCeilingRemainderBoundsDelivery(t *testing.T) {
	impl := decidetest.Implemented("h1", 1)
	fixed := decidetest.FixDone("h1", "h2")
	planner := decidetest.DoneRow(config.RolePlanner)
	for _, tc := range []struct {
		name   string
		change func(*Facts)
		rows   []ledger.Attempt
		act    ActionKind
		hold   string
		wait   string
	}{
		{name: "part open", change: func(o *Facts) { o.RemainderPart.State = "open" }, act: ActImplement, wait: "waiting for ceiling split part #8"},
		{name: "part missing", change: func(o *Facts) { o.RemainderPart = github.Issue{} }, act: ActPlan, hold: "Ceiling split part #8 is missing or did not close completed."},
		{name: "part not planned", change: func(o *Facts) { o.RemainderPart.StateReason = "not_planned" }, act: ActWait, hold: "did not close completed."},
		{name: "scope edited", change: func(o *Facts) { o.Issue.Body += "\n\nMore." }, act: ActImplement, hold: "The recorded remainder scope changed."},
		{name: "title edited", change: func(o *Facts) { o.Issue.Title += " (edited)" }, act: ActImplement, hold: "The recorded remainder scope changed."},
		{name: "marker added", change: func(o *Facts) { o.Issue.Body += "\n\n" + issue.KeyMarker(issue.KindStatement, "x") }, act: ActImplement, hold: "The recorded remainder scope changed."},
		{name: "plan keeps the outcome", change: func(o *Facts) { o.Plan = &issue.Plan{} }, act: ActImplement, hold: "The replacement plan does not exclude the moved outcome."},
		{name: "second plan", rows: []ledger.Attempt{planner}, act: ActPlan, hold: "The remainder planner grant is spent."},
		{name: "outcome already met", act: ActCloseMet},
		{name: "author after two repairs", rows: []ledger.Attempt{planner, impl, fixed, fixed}, act: ActImplement},
		{
			name: "third author",
			rows: []ledger.Attempt{planner, impl, fixed, impl},
			act:  ActImplement,
			hold: "Remainder grants used: 1 of 1 planner, 2 of 2 author.",
		},
		{name: "another triage", act: ActTriage, hold: "The bounded remainder delivery stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := ceilRemainder(tc.rows...)
			if tc.change != nil {
				tc.change(&o)
			}
			act := Action{Kind: tc.act, Reason: "next"}

			got := ceilingAction(o, act, decidetest.SpendLimits())

			switch {
			case tc.hold != "":
				ceilWantHold(t, got, tc.hold)
			case tc.wait != "":
				if got.Kind != ActWait || got.Reason != tc.wait {
					t.Errorf("action = %s (%s), want %q", got.Kind, got.Reason, tc.wait)
				}
			case got != act:
				t.Errorf("action = %+v, want %+v", got, act)
			}
		})
	}
}

// Rejects holding a remainder's stopped planner or author without what it said,
// and linking a further prerequisite for it.
func TestCeilingRemainderStopKeepsItsNeed(t *testing.T) {
	const what, why = "The queue contract needs clarification.", "The design leaves retry ordering open."
	for _, tc := range []struct {
		name, role string
		need       ledger.Need
		want       string
	}{
		{"design", config.RolePlanner, ledger.Need{Kind: ledger.NeedDesign}, ""},
		{"split", config.RolePlanner, ledger.Need{Kind: ledger.NeedSplit, State: "Retries are still unreported."}, "Retries are still unreported."},
		{"prerequisite", config.RolePlanner, ledger.Need{Kind: ledger.NeedPrerequisite, Issue: 42}, "#42"},
		{"maintainer", config.RolePlanner, ledger.Need{Kind: ledger.NeedMaintainer, Category: "outside", Do: "Choose the retry order."}, "Choose the retry order."},
		{"author design", config.RoleImplementer, ledger.Need{Kind: ledger.NeedDesign}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			need := tc.need
			need.Summary, need.What, need.Why = "The remainder needs a decision", what, why
			o := ceilRemainder(decidetest.StoppedRow(tc.role, need))
			o.Spend.Outcome = issues.AtCeiling

			got := derive(o, decidetest.SpendLimits())

			if got.Kind != ActEscalate || got.Statement == nil {
				t.Fatalf("action = %s (%s), want a hold", got.Kind, got.Reason)
			}
			said := got.Statement.Summary + "\n" + got.Statement.Blocks + "\n" + got.Statement.Why + "\n" + got.Statement.Do
			wants := []string{what, why, tc.want}
			// A maintainer need keeps its own hold.
			if need.Kind != ledger.NeedMaintainer {
				wants = append(wants, "The bounded remainder delivery stopped")
			}
			for _, want := range wants {
				if !strings.Contains(said, want) {
					t.Errorf("hold omits %q:\n%s", want, said)
				}
			}
		})
	}
}
