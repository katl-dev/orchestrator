package decide

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func unblockFacts(rows ...ledger.Attempt) Facts {
	return Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: rows}}}
}

func unblockRequirementStop(scope string) ledger.Attempt {
	need := ledger.Need{
		Kind:     ledger.NeedMaintainer,
		Category: ledger.CategoryRequirement,
		Scope:    scope,
		Summary:  "Two requirements conflict",
		What:     "A split rewrites its source.",
		Why:      "A label cannot vouch for a rewrite.",
		Do:       "Allow one or the other.",
	}
	return decidetest.StoppedRow(config.RoleImplementer, need, decidetest.WithStarted(decidetest.PlanStarted))
}

func unblockJudgment(disposition string, mutate ...func(*ledger.Attempt)) ledger.Attempt {
	row := decidetest.DoneRow(config.RoleRequirementJudge, func(a *ledger.Attempt) {
		a.Requirement = &ledger.RequirementJudgment{
			Stop:        decidetest.PlanStarted,
			Disposition: disposition,
			Answer:      &ledger.RequirementAnswer{Question: "How can admission be bound?", Missing: "Reserved authority.", Steps: "Decide which constraint to keep."},
		}
	})
	for _, m := range mutate {
		m(&row)
	}
	return row
}

// Reject judging a stop without local authority, spend or an attempt left,
// granting a second judgment between releases, and losing the judge's answer.
func TestRequirementStopRoutes(t *testing.T) {
	spend := func(outcome issues.SpendOutcome) func(*Facts) {
		return func(o *Facts) { o.Spend.Outcome = outcome }
	}
	design := unblockJudgment(ledger.RequirementDesign, func(a *ledger.Attempt) {
		a.Need = &ledger.Need{Kind: ledger.NeedDesign, What: "How can admission be bound?", Why: "w"}
	})
	local := unblockRequirementStop(ledger.RequirementLocal)
	for _, tc := range []struct {
		name  string
		rows  []ledger.Attempt
		setup func(*Facts)
		want  ActionKind
		says  string
	}{
		{name: "local stop is judged", rows: []ledger.Attempt{local}, want: ActJudgeRequirement},
		{name: "legacy scope", rows: []ledger.Attempt{unblockRequirementStop("")}, want: ActEscalate},
		{name: "reserved", rows: []ledger.Attempt{unblockRequirementStop(ledger.RequirementReserved)}, want: ActEscalate},
		{name: "ceiling", rows: []ledger.Attempt{local}, setup: spend(issues.AtCeiling), want: ActEscalate, says: "ceiling"},
		{name: "cap", rows: []ledger.Attempt{local}, setup: spend(issues.AtCap), want: ActEscalate, says: "ceiling"},
		{name: "no attempt left", rows: []ledger.Attempt{decidetest.FailedRow(config.RoleImplementer, ""), decidetest.FailedRow(config.RoleImplementer, ""), local}, want: ActEscalate, says: "ordinary attempt"},
		{name: "a judge checkpoint awaits application", rows: []ledger.Attempt{local, unblockJudgment("", func(a *ledger.Attempt) { a.Outcome = "" })}, want: ActApplyRequirement},
		{name: "an answer awaits application", rows: []ledger.Attempt{local, unblockJudgment("")}, want: ActApplyRequirement},
		{name: "refusal", rows: []ledger.Attempt{local, unblockJudgment(ledger.RequirementRefuse)}, want: ActEscalate, says: "Decide which constraint to keep."},
		{name: "hold", rows: []ledger.Attempt{local, unblockJudgment(ledger.RequirementHold, func(a *ledger.Attempt) { a.Requirement.Detail = "comments changed" })}, want: ActEscalate, says: "comments changed"},
		{name: "design", rows: []ledger.Attempt{local, design}, want: ActTriage, says: "How can admission be bound?"},
		{name: "a second conflict", rows: []ledger.Attempt{local, unblockJudgment(ledger.RequirementDecide), decidetest.StoppedRow(config.RoleImplementer, *local.Need, decidetest.WithStarted(time.Now()))}, want: ActEscalate, says: "grant between maintainer releases is spent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := unblockFacts(tc.rows...)
			if tc.setup != nil {
				tc.setup(&o)
			}
			got := derive(o, decidetest.TriageLimits)
			text := got.Reason
			if got.Statement != nil {
				text += " " + got.Statement.Blocks + " " + got.Statement.Do
			}
			if got.Kind != tc.want || !strings.Contains(text, tc.says) {
				t.Errorf("next = %s (%s), want %s saying %q", got.Kind, text, tc.want, tc.says)
			}
		})
	}
}

// Reject a decision granting the author a new attempt above the spend cap.
func TestRequirementDecisionDoesNotLiftTheCap(t *testing.T) {
	o := unblockFacts(unblockRequirementStop(ledger.RequirementLocal), unblockJudgment(ledger.RequirementDecide, func(a *ledger.Attempt) { a.Requirement.Applied = time.Now() }))
	o.Spend.Outcome = issues.AtCap

	got := derive(o, decidetest.TriageLimits)

	if got.Kind != ActEscalate || got.Statement.Cause != ledger.CauseSpend {
		t.Errorf("next = %+v, want a spend hold", got)
	}
}

// Reject starting a judge that has no profile to run on.
func TestRequirementStopWithoutAJudgeProfileHolds(t *testing.T) {
	c := ruled(decidetest.TriageLimits)
	c.Rules.NoRequirementJudge = true

	got := c.Derive(unblockFacts(unblockRequirementStop(ledger.RequirementLocal)))

	if got.Kind != ActEscalate || got.Job != nil || !strings.Contains(got.Statement.Blocks, "No Requirement judge profile is available.") {
		t.Errorf("next = %+v", got)
	}
}

// Reject proceeding with the approved head while a released requirement stop
// is still live, or leaving it live after an author finishes without changes.
func TestReleasedRequirementRetries(t *testing.T) {
	stop := unblockRequirementStop("")
	released := []ledger.Attempt{
		stop,
		decidetest.KindlingRow(ledger.OutcomeEscalated, func(a *ledger.Attempt) {
			a.Statement = &ledger.Statement{Cause: ledger.CauseNeed, Raised: stop.Started}
		}),
		decidetest.KindlingRow(ledger.OutcomeReleased),
	}
	next := decidetest.WithStarted(time.Now())
	timeout := decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeTimeout, next)
	timeout.Need = stop.Need
	for _, tc := range []struct {
		name string
		rows []ledger.Attempt
		want ActionKind
	}{
		{"just released", nil, ActImplement},
		{"failed", []ledger.Attempt{decidetest.FailedRow(config.RoleImplementer, "harness failed", next)}, ActImplement},
		{"timeout with need", []ledger.Attempt{timeout}, ActImplement},
		{"checks failed", []ledger.Attempt{decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeChecksFailed, next)}, ActImplement},
		{"operator stop then failure", []ledger.Attempt{decidetest.OperatorStoppedRow(config.RoleImplementer, next), decidetest.FailedRow(config.RoleImplementer, "harness failed", next)}, ActImplement},
		{
			"a later harness release",
			[]ledger.Attempt{
				decidetest.FailedRow(config.RoleImplementer, "harness failed", next),
				decidetest.KindlingRow(ledger.OutcomeEscalated, func(a *ledger.Attempt) {
					a.Statement = &ledger.Statement{Cause: ledger.CauseHarness, Raised: time.Now()}
				}),
				decidetest.KindlingRow(ledger.OutcomeReleased),
			},
			ActImplement,
		},
		{"done without changes", []ledger.Attempt{decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeNoChanges, next)}, ActMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := unblockFacts(slices.Concat(released, tc.rows)...)
			o.PR, o.CI = githubtest.OpenPR("h1", false), issue.CISuccess
			o.Review = &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove}

			got := derive(o, decidetest.TriageLimits)

			if got.Kind != tc.want {
				t.Errorf("next = %s (%s), want %s", got.Kind, got.Reason, tc.want)
			}
		})
	}
}

func unblockTriaged(decision ledger.Triage, mutate ...func(*ledger.Attempt)) ledger.Attempt {
	row := decidetest.TriageRow(decision, func(a *ledger.Attempt) { a.Final = true })
	for _, m := range mutate {
		m(&row)
	}
	return row
}

// Reject carrying out an ordinary decision of a final triage, losing the stop
// it was asked about, and replacing a maintainer's statement with advice.
func TestFinalTriageRoutes(t *testing.T) {
	statement := ledger.Triage{
		Action:  ledger.TriageMaintainer,
		Reason:  "The lease format needs a decision.",
		Summary: "Choose the lease format",
		Why:     "It changes a public contract.",
		Do:      "Record the format.",
	}
	categorised := func(category string) ledger.Triage { s := statement; s.Category = category; return s }
	stopped := decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeNoProgress)
	finalLink := unblockTriaged(ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{30}})
	links := func(n int, last ledger.Attempt) []ledger.Attempt {
		var rows []ledger.Attempt
		for range n {
			rows = append(rows, finalLink, decidetest.KindlingRow(ledger.OutcomeDeferred))
		}
		// A mechanical link is not a triage decision.
		rows = append(rows, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{29}})
		return append(rows, stopped, last)
	}
	for _, tc := range []struct {
		name     string
		rows     []ledger.Attempt
		want     ActionKind
		cause    string
		says     string
		category string
	}{
		{name: "existing", rows: []ledger.Attempt{stopped, finalLink}, want: ActUnblock},
		{name: "retry", rows: []ledger.Attempt{stopped, unblockTriaged(ledger.Triage{Action: ledger.TriageRetry})}, want: ActEscalate, cause: ledger.CauseBudget, says: "The final triage returned retry"},
		{name: "close", rows: []ledger.Attempt{stopped, unblockTriaged(ledger.Triage{Action: ledger.TriageClose})}, want: ActEscalate, cause: ledger.CauseBudget, says: "The final triage returned close_issue"},
		{name: "task", rows: []ledger.Attempt{stopped, unblockTriaged(ledger.Triage{Action: ledger.TriageTask})}, want: ActEscalate, cause: ledger.CauseBudget, says: "The final triage returned task"},
		{name: "split", rows: []ledger.Attempt{stopped, unblockTriaged(ledger.Triage{Action: ledger.TriageSplit})}, want: ActEscalate, cause: ledger.CauseBudget, says: "The final triage returned split"},
		{name: "failed", rows: []ledger.Attempt{stopped, decidetest.FailedRow(config.RoleTriager, "signed out", func(a *ledger.Attempt) { a.Final = true })}, want: ActEscalate, cause: ledger.CauseBudget, says: "The final triage did not finish"},
		{name: "maintainer", rows: []ledger.Attempt{stopped, unblockTriaged(categorised(ledger.CategoryInstallation))}, want: ActEscalate, cause: ledger.CauseTriage, category: ledger.CategoryInstallation},
		{name: "unrecognised category", rows: []ledger.Attempt{stopped, unblockTriaged(categorised("security"))}, want: ActEscalate, cause: ledger.CauseTriage},
		{name: "fourth final link", rows: links(3, finalLink), want: ActUnblock},
		{name: "fifth final link", rows: links(4, finalLink), want: ActEscalate, cause: ledger.CauseBudget, says: "after 4 final links"},
		{name: "fifth after release", rows: links(4, finalLink)[:0:0], want: ActUnblock},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := tc.rows
			if len(rows) == 0 {
				rows = links(4, finalLink)
				rows = slices.Insert(rows, len(rows)-2, decidetest.KindlingRow(ledger.OutcomeReleased))
			}

			got := derive(unblockFacts(rows...), decidetest.TriageLimits)

			if got.Kind != tc.want {
				t.Fatalf("next = %s (%s), want %s", got.Kind, got.Reason, tc.want)
			}
			if tc.cause == "" {
				return
			}
			st := got.Statement
			if st.Cause != tc.cause || !strings.Contains(st.Blocks, tc.says) || st.Category != tc.category {
				t.Errorf("statement = %+v", st)
			}
			if tc.cause == ledger.CauseTriage && (st.Summary != statement.Summary || st.Why != statement.Why || st.Do != statement.Do || st.Blocks != statement.Reason) {
				t.Errorf("statement = %+v, want the triager's fields", st)
			}
		})
	}
}

// Reject losing the reason the triager saw, or a closure refusal, from a final
// triage's hold.
func TestFinalTriageReportsWhyItStopped(t *testing.T) {
	row := unblockTriaged(ledger.Triage{Action: ledger.TriageRetry}, func(a *ledger.Attempt) {
		a.TriageTarget = &ledger.TriageTarget{Stop: "the implementer stopped on the lease format"}
	})

	got := derive(unblockFacts(row), decidetest.TriageLimits)

	if got.Statement == nil || !strings.Contains(got.Statement.Blocks, "the implementer stopped on the lease format") {
		t.Errorf("next = %+v", got)
	}
}

// Reject skipping final triage at either bound, spending the final grant on a
// retry, asking again for a refused final decision, and offering it closure
// assessment.
func TestTriageTerms(t *testing.T) {
	stop := decidetest.StoppedRow(config.RolePlanner, decidetest.PrerequisiteNeed(), decidetest.WithDetail(""))
	ran := decidetest.DoneRow(config.RoleTriager, func(a *ledger.Attempt) { a.Triage = &ledger.Triage{Action: ledger.TriageRetry} })
	existing := ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{39}}
	refused := decidetest.KindlingRow(ledger.OutcomeRefused, decidetest.WithDetail("#39 is not an open issue"))
	for _, tc := range []struct {
		name       string
		rows       []ledger.Attempt
		generation int
		landed     int
		final      bool
		says       string
	}{
		{name: "ordinary", rows: []ledger.Attempt{stop}},
		{name: "allowance spent", rows: []ledger.Attempt{ran, ran, stop}, final: true},
		{name: "generation bound", rows: []ledger.Attempt{stop}, generation: MaxTriageGeneration, final: true},
		{name: "refused ordinary decision", rows: []ledger.Attempt{stop, decidetest.TriageRow(existing), refused}, says: "#39 is not an open issue"},
		{name: "a landed split restores one", rows: []ledger.Attempt{ran, ran, stop}, landed: 1},
		{name: "a release restores the allowance", rows: []ledger.Attempt{ran, ran, decidetest.KindlingRow(ledger.OutcomeEscalated), decidetest.KindlingRow(ledger.OutcomeReleased), stop}},
		{name: "generation bound beats landed splits", rows: []ledger.Attempt{stop}, generation: MaxTriageGeneration, landed: 2, final: true},
		{name: "credit is capped", rows: []ledger.Attempt{ran, ran, ran, ran, ran, ran, stop}, landed: 6, final: true},
		{name: "credit below the cap", rows: []ledger.Attempt{ran, ran, ran, ran, ran, stop}, landed: 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := unblockFacts(tc.rows...)
			o.Generation, o.LandedSplits = tc.generation, tc.landed

			got := derive(o, decidetest.TriageLimits)

			if got.Kind != ActTriage {
				t.Fatalf("next = %s (%s), want triage", got.Kind, got.Reason)
			}
			if order := decidetest.TriageOf(got.Job); order.Final != tc.final || !strings.Contains(order.Reason, tc.says) {
				t.Errorf("order = %+v, want final %t saying %q", order, tc.final, tc.says)
			}
		})
	}
	t.Run("refused final decision", func(t *testing.T) {
		got := derive(unblockFacts(stop, unblockTriaged(existing), refused), decidetest.TriageLimits)

		if got.Kind != ActEscalate || !strings.Contains(got.Statement.Blocks, "(existing): #39 is not an open issue") ||
			!strings.Contains(got.Statement.Blocks, stop.Need.Summary) {
			t.Errorf("next = %+v, want a hold naming the refusal and the stop", got)
		}
	})
}

// Rejects sending the original stop straight to an author when the designer
// disagrees with a closure, and offering the next triage closure again.
func TestStandingIssueReturnsToTriageWithoutClosure(t *testing.T) {
	stop := decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "The queue contract changed."})
	decision := decidetest.TriageRow(ledger.Triage{Action: ledger.TriageClose}, decidetest.WithStarted(decidetest.PlanStarted), func(a *ledger.Attempt) { a.TriageTarget = &ledger.TriageTarget{} })
	stands := decidetest.EndedRow(config.RoleDesigner, issue.ClosureStands, func(a *ledger.Attempt) { a.ClosureFor = decidetest.PlanStarted })

	got := derive(unblockFacts(stop, decision, stands), decidetest.TriageLimits)

	if got.Kind != ActTriage || !decidetest.TriageOf(got.Job).FollowClosure {
		t.Errorf("next = %+v, want a triage that may not close", got)
	}
}

// Rejects handing an ordinary triage over at its first failed run or
// forgetting why it was due, and retrying without bound.
func TestTriageIsAskedAgainAfterAFailedRun(t *testing.T) {
	stop := decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "The queue contract changed."})
	failed := decidetest.FailedRow(config.RoleTriager, "exit 1")
	limits := decidetest.TriageLimits
	limits.Triages = 1
	due := derive(unblockFacts(stop), limits)

	again := derive(unblockFacts(stop, failed), limits)

	if again.Kind != ActTriage || decidetest.TriageOf(again.Job).Final || again.Reason != due.Reason {
		t.Errorf("next = %s (%s), want the same triage (%s)", again.Kind, again.Reason, due.Reason)
	}
	bound := derive(unblockFacts(stop, failed, failed), limits)
	if bound.Kind != ActEscalate || bound.Statement.Cause != ledger.CauseHarness {
		t.Errorf("after two failed runs next = %+v, want a harness hold", bound)
	}
}

// Replanning at the attempt limit buys a planner and author run.
func TestReplanAfterSpentAttemptsPlansAgain(t *testing.T) {
	limits := decidetest.TriageLimits
	limits.Attempts = 1
	rows := []ledger.Attempt{decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite}, decidetest.WithCost(3))}
	for i := range 2 {
		key := decidetest.PlanStarted.Add(time.Duration(i) * time.Hour)
		rows = append(rows, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReplanned, Replan: &ledger.ReplanCompletion{TriageStarted: key}})
		if got := derive(unblockFacts(rows...), limits); got.Kind != ActPlan {
			t.Fatalf("after replan %d: next = %s (%s), want a plan", i+1, got.Kind, got.Reason)
		}
		if got := AttemptAllowance(ledger.Ledger{Attempts: rows}, config.RoleImplementer, 1, nil); got != i+2 {
			t.Errorf("author allowance = %d, want %d", got, i+2)
		}
	}
}

// A linked prerequisite must not buy another author attempt as a deferral would.
func TestPrerequisiteLinksPreserveAuthorAttemptLimits(t *testing.T) {
	for _, role := range []string{config.RolePlanner, config.RoleImplementer} {
		t.Run(role, func(t *testing.T) {
			var rows []ledger.Attempt
			for i := range decidetest.TriageLimits.Attempts {
				n := 30 + i
				rows = append(rows, decidetest.StoppedRow(role, decidetest.PrerequisiteNeed(n)),
					ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{n}})
			}
			o := unblockFacts(rows...)
			if role == config.RoleImplementer {
				o = unblockFacts(append([]ledger.Attempt{decidetest.Planned()}, rows...)...)
				o.Plan = decidetest.InForce
			}

			got := derive(o, decidetest.TriageLimits)

			if got.Kind != ActTriage {
				t.Errorf("next = %s (%s), want triage once the attempts are spent", got.Kind, got.Reason)
			}
		})
	}
}

// Only a recorded merge that the head lacks warrants rebasing a rejected head
// first. Reject sending the author back to the stale head, rebasing on an
// incorporated prerequisite, or forgetting findings once CI fails.
func TestRejectedPRWithMergedPrerequisite(t *testing.T) {
	missing := issue.MergedPrerequisite{Issue: 41, Commit: "m"}
	incorporated := missing
	incorporated.InHead = true
	for _, tc := range []struct {
		name   string
		merged []issue.MergedPrerequisite
		want   ActionKind
	}{
		{"missing from the head", []issue.MergedPrerequisite{missing}, ActRebase},
		{"incorporated", []issue.MergedPrerequisite{incorporated}, ActImplement},
		{"none recorded", nil, ActImplement},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := unblockFacts(decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("h1")), decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeChanges, "h1"))
			o.PR, o.CI = githubtest.OpenPR("h1", false), issue.CISuccess
			o.Review = &issue.Review{Head: "h1", Verdict: ledger.OutcomeChanges}
			o.LatestReview, o.Prerequisites = o.Review, tc.merged

			got := derive(o, decidetest.TriageLimits)

			if got.Kind != tc.want {
				t.Fatalf("next = %s (%s), want %s", got.Kind, got.Reason, tc.want)
			}
			if got.Kind == ActImplement {
				if fix := decidetest.FixOf(got.Job); fix == nil || fix.Head != "h1" {
					t.Errorf("fix = %+v, want the reviewed head", fix)
				}
			}
		})
	}
}

// A closed blocker stops consuming a wait but still occupies its relation.
func TestLinkedWaitFollowsTheBlockerState(t *testing.T) {
	linked := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{30}}
	for _, open := range []bool{true, false} {
		t.Run(fmt.Sprintf("open=%t", open), func(t *testing.T) {
			o := unblockFacts(decidetest.StoppedRow(config.RolePlanner, decidetest.PrerequisiteNeed(30)), linked)
			if open {
				o.BlockedBy = []int{30}
			}
			if got := derive(o, decidetest.TriageLimits); (got.Kind == ActWait) != open {
				t.Errorf("next = %s (%s)", got.Kind, got.Reason)
			}
		})
	}
}

// Reject sending a stop that names open prerequisites to triage or a hold when
// the triage budgets are spent, and linking a mechanical role's without bound.
func TestStopNamingPrerequisitesLinksFirst(t *testing.T) {
	ran := decidetest.DoneRow(config.RoleTriager)
	deferred := decidetest.KindlingRow(ledger.OutcomeDeferred)
	stop := func(role string) ledger.Attempt { return decidetest.StoppedRow(role, decidetest.PrerequisiteNeed(30)) }
	for _, tc := range []struct {
		name       string
		rows       []ledger.Attempt
		generation int
	}{
		{name: "spent triage", rows: []ledger.Attempt{ran, deferred, ran, deferred, stop(config.RolePlanner)}},
		{name: "generation bound", rows: []ledger.Attempt{stop(config.RolePlanner)}, generation: MaxTriageGeneration},
		{name: "implementer", rows: []ledger.Attempt{stop(config.RoleImplementer)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := unblockFacts(tc.rows...)
			o.Generation = tc.generation

			if got := derive(o, decidetest.TriageLimits); got.Kind != ActUnblock {
				t.Errorf("next = %s (%s), want the link", got.Kind, got.Reason)
			}
		})
	}
	t.Run("fixer bound", func(t *testing.T) {
		var rows []ledger.Attempt
		for i := range decidetest.Limits.Attempts + 1 {
			need := decidetest.PrerequisiteNeed(30 + i)
			rows = append(rows, decidetest.EndedRow(config.RoleFixer, ledger.OutcomeNotMechanical, func(a *ledger.Attempt) { a.Need = &need }))
			o := unblockFacts(rows...)
			if linked := o.PrerequisiteToLink(decidetest.Limits) != nil; linked != (i < decidetest.Limits.Attempts) {
				t.Fatalf("stop %d: linked = %t", i+1, linked)
			}
			rows = append(rows, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{30 + i}})
		}
	})
}

// A resolver that stopped on a prerequisite has still given up on the head.
func TestLinkedResolverStopStillEscalatesTheRebase(t *testing.T) {
	need := decidetest.PrerequisiteNeed(30)
	o := unblockFacts(
		decidetest.EndedRow(config.RoleResolver, ledger.OutcomeNotMechanical, decidetest.WithFrom("h1"), func(a *ledger.Attempt) { a.Need = &need }),
		ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{30}},
	)
	o.PR, o.Conflict = githubtest.OpenPR("h1", true), true

	if got := derive(o, decidetest.Limits); got.Kind != ActRebase || !got.Escalated {
		t.Errorf("next = %+v, want the author rebase", got)
	}
}

// A deferral on a legacy singular blocker credits nothing while it is open and
// two attempts once it closed.
func TestLegacyDeferralCreditsOnceItsBlockerCloses(t *testing.T) {
	l := ledger.Ledger{Attempts: []ledger.Attempt{{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blocker: 32}}}
	if open, closed := AttemptAllowance(l, config.RoleImplementer, 1, []int{32}), AttemptAllowance(l, config.RoleImplementer, 1, nil); open != 1 || closed != 3 {
		t.Errorf("allowance = %d while open and %d once closed, want 1 and 3", open, closed)
	}
}

// A release whose prerequisite link was refused lets work continue, when
// triage is not available to take the refusal.
func TestRefusedReleasedLinkLetsWorkContinue(t *testing.T) {
	rows := append(decidetest.StoppedBy(config.RolePlanner, decidetest.BlockedNeed), decidetest.KindlingRow(ledger.OutcomeRefused))
	o := unblockFacts(rows...)
	o.NamedOpen, o.Generation = []int{30}, MaxTriageGeneration

	if got := derive(o, decidetest.TriageLimits); got.Kind != ActPlan {
		t.Errorf("next = %s (%s), want a plan", got.Kind, got.Reason)
	}
}
