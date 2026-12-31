package control

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/spend"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Use real review and checker results. A different checked blocker in the
// second round must qualify, while rewording a carry must leave the route alone.
func reviewedScopeFixture(t *testing.T, plan, carry bool, ceiling, cap float64) (*fixture, *scriptedReviewer) {
	t.Helper()
	first := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("alpha", 1, issue.GroundDoneWhen, 0))
	second := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("beta", 1, issue.GroundDoneWhen, 0))
	if carry {
		second = jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("alpha", 1, issue.GroundDoneWhen, 1))
	}
	f, h := diagnosisFixture(t, first, jobstest.ConfirmReview(first), second, jobstest.ConfirmReview(second))
	limits := &f.s.config().Limits
	limits.ReviewRounds = 2
	limits.RescopeAt.Ordinary, limits.SpendCap.Ordinary = ceiling, cap
	for name, model := range f.s.config().Models {
		model.Price.Input = 100_000
		f.s.config().Models[name] = model
	}
	if !plan {
		f.edit(func(st *githubtest.State) {
			st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelNoPlan})
		})
	}
	f.approvedPR(write(t, "alpha"))
	f.clearReviews()
	f.seed(func(d *issue.Document) {
		a := &d.Ledger.Attempts[len(d.Ledger.Attempts)-1]
		a.Cost, a.Started = 0.1, time.Now().Add(-time.Minute)
		if plan {
			p := decidetest.Planned()
			p.Usage = []ledger.ModelUsage{{}} // a complete zero-dollar bill
			value := issue.Plan{Started: p.Started, Text: "Deliver alpha and beta."}
			issue.AddRecord(&d.Plans, value, 7, issue.KeyMarker(issue.KindPlan, ledger.TimeKey(p.Started)), renderPlan(value))
			d.Ledger.Attempts = append([]ledger.Attempt{p}, d.Ledger.Attempts...)
		}
	})
	f.replanStep(decide.ActReview)
	// The first review already costs more than half the issue's spend.
	if next := f.next(); next.Kind != decide.ActImplement {
		t.Fatalf("costly first review interrupted the first fix: %+v", next)
	}
	head := f.repo.Commit(issue.BranchName(7), map[string]string{"beta": "independent beta\n"}, "deliver beta")
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
	f.seed(func(d *issue.Document) {
		d.Ledger.Attempts = append(d.Ledger.Attempts, decidetest.DoneRow(config.RoleImplementer, decidetest.WithStarted(time.Now()), decidetest.WithHead(head), decidetest.WithProfile("two/c/low"),
			func(a *ledger.Attempt) { a.Usage = []ledger.ModelUsage{{}} }))
	})
	f.replanStep(decide.ActReview)
	return f, h
}

const continueReviewedScope = `{"action":"continue","reason":"Both findings concern one delivery","affected_attempts":[],"scope_verdict":"keep","scope_reason":"The diff is small. Both new blockers affect the same outcome even though correcting them took most of the spend.","scope_outcomes":null,"scope_findings":null,"scope_diff":null,"fix_action":null,"component":null}`

// Reject an extra grant on restart, an assessment after only one new blocker,
// and continuation through an existing hold or either dollar limit.
func TestEarlyReviewedScopeRoutes(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		plan, carry                    bool
		ceiling, cap                   float64
		noSplit, disabled, hold, stale bool
		result                         string
		want                           decide.ActionKind
	}{
		{name: "direct", ceiling: 5, cap: 20, result: continueReviewedScope, want: decide.ActPlanStop},
		{name: "planned", plan: true, ceiling: 5, cap: 20, result: continueReviewedScope, want: decide.ActTriage},
		{name: "carried", plan: true, carry: true, ceiling: 5, cap: 20, want: decide.ActTriage},
		{name: "disabled", ceiling: 5, cap: 20, disabled: true, want: decide.ActPlanStop},
		{name: "split allowance spent", ceiling: 5, cap: 20, noSplit: true, want: decide.ActPlanStop},
		{name: "failed", ceiling: 5, cap: 20, result: "{}", want: decide.ActPlanStop},
		{name: "hold", ceiling: 5, cap: 20, hold: true, result: continueReviewedScope, want: decide.ActRecordHold},
		{name: "stale", ceiling: 5, cap: 20, stale: true, result: continueReviewedScope, want: decide.ActReview},
		{name: "lower crossing", ceiling: 3, cap: 20, result: continueReviewedScope, want: decide.ActEscalate},
		{name: "outer crossing", ceiling: 3, cap: 3.5, result: continueReviewedScope, want: decide.ActEscalate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := reviewedScopeFixture(t, tc.plan, tc.carry, tc.ceiling, tc.cap)
			if tc.disabled {
				delete(f.s.config().Roles, config.RoleDiagnoser)
			}
			if tc.noSplit {
				f.s.config().Limits.Triages = 0
			}
			calls := 4
			if tc.result != "" {
				h.results = append(h.results, tc.result)
				f.replanStep(decide.ActDiagnose)
				calls++
				briefHas(t, h.specs[4].Brief,
					[]string{"Early scope assessment", "/launch/diff.patch", "2 files", "Share: 96.0%", "new blocker"}, nil)
				rec := f.lastAttempt(config.RoleDiagnoser)
				if !rec.CeilingDiagnosis.Early || rec.CeilingDiagnosis.Blocked == "" ||
					len(rec.CeilingDiagnosis.Scope.Rejections) != 2 || rec.Cost <= 0 {
					t.Fatalf("diagnosis grant: %+v", rec)
				}
			}
			if tc.hold {
				f.edit(func(st *githubtest.State) {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
				})
			}
			if tc.stale {
				head := f.repo.Commit(issue.BranchName(7), map[string]string{"beta": "changed after diagnosis\n"}, "move the head")
				f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
			}
			f.restartReplan()
			got := f.next()
			if got.Kind != tc.want || got.Recovery || len(h.specs) != calls {
				t.Fatalf("next = %+v, model calls = %d, want %s with %d calls", got, len(h.specs), tc.want, calls)
			}
			if tc.want == decide.ActEscalate {
				f.replanStep(decide.ActEscalate)
				assertHeld(t, f)
				if len(h.specs) != calls {
					t.Fatal("ceiling crossing bought another diagnosis")
				}
			}
		})
	}
}

// A real fault can explain the review stop while both reviewed outcomes still
// need separate deliveries. Reject same-scope recovery or moving its head
// before restricted triage. A fault alone uses ordinary recovery unless the
// issue crosses the ceiling while waiting.
func TestEarlyReviewedScopeWithKindlingFault(t *testing.T) {
	for _, mode := range []string{"divide", "keep", "unknown", "crossing while waiting", "scope only", "stale scope", "stale head", "invalid citation"} {
		t.Run(mode, func(t *testing.T) {
			crossing := mode == "crossing while waiting"
			faultAlone := mode == "keep" || mode == "unknown" || crossing
			ceiling := 5.0
			if faultAlone && !crossing {
				ceiling = 15
			}
			f, h := reviewedScopeFixture(t, true, false, ceiling, 20)
			f.s.config().Self.Sources = []string{"kindling/"}
			f.s.config().Self.Rebuild = []string{"rebuild"}
			old := f.repo.Run(f.repo.Origin, "rev-parse", "main")
			f.s.setBuildCommit(old)
			f.add(github.Issue{Number: 41, Title: "Fix the review loop", Labels: labelsNamed("kindling", "bug")})
			reviewer, checker := f.lastAttempt(config.RoleReviewer), f.lastAttempt(config.RoleChecker)
			head := reviewer.Head
			scope := `"scope_verdict":"keep","scope_reason":"The diff and both new blockers describe one outcome despite the review cost."`
			if mode == "unknown" {
				scope = `"scope_verdict":"unknown","scope_reason":"The diff and checked rejections leave the boundaries unclear, even after substantial review spend."`
			}
			if !faultAlone {
				citation := reviewer.Started.Format(time.RFC3339Nano) + "/1"
				if mode == "invalid citation" {
					citation = reviewer.Started.Format(time.RFC3339Nano) + "/40"
				}
				scope = fmt.Sprintf(`"scope_verdict":"divide","scope_reason":"The compact diff still has two outcomes, checked in two distinct rejections that dominate spend.","scope_outcomes":["Parse alpha","Store beta"],"scope_findings":[%q],"scope_diff":%q`, citation, head)
			}
			answer := fmt.Sprintf(`{"action":"seter","reason":"The checker misreads the delivery.","blocked_by":[41],"affected_attempts":[%q],"fix_action":"existing","component":"control-plane",%s}`, checker.Started.Format(time.RFC3339Nano), scope)
			if mode == "scope only" {
				answer = fmt.Sprintf(`{"action":"scope","reason":"The checked change should be divided.","affected_attempts":[],"fix_action":null,"component":null,%s}`, scope)
			}
			h.results = append(h.results, answer)
			f.replanStep(decide.ActDiagnose)
			if mode == "scope only" {
				if next := f.next(); next.Kind != decide.ActTriage || !next.Restricted {
					t.Fatalf("scope alone did not go straight to restricted triage: %+v", next)
				}
				return
			}
			if mode == "invalid citation" {
				if next := f.next(); next.Kind != decide.ActTriage || next.Restricted {
					t.Fatalf("invalid division changed route: %+v", next)
				}
				return
			}
			if mode == "stale scope" || mode == "stale head" {
				want := decide.ActTriage
				if mode == "stale scope" {
					f.edit(func(st *githubtest.State) { st.Issue.Body = "The source scope changed during diagnosis." })
				} else {
					moved := f.repo.Commit(issue.BranchName(7), map[string]string{"beta": "new delivery\n"}, "change the head")
					f.edit(func(st *githubtest.State) { st.PR.Head.SHA = moved })
					want = decide.ActReview
				}
				f.restartReplan()
				if next := f.next(); next.Kind != want || next.Restricted {
					t.Fatalf("stale evidence authorised a link or restricted triage: %+v", next)
				}
				return
			}
			f.replanStep(decide.ActUnblock)
			if faultAlone {
				deferral := f.document().Ledger.LastGrant()
				if deferral.Outcome != ledger.OutcomeDeferred || deferral.CeilingDiagnosis != nil {
					t.Fatalf("fault below the ceiling did not make an ordinary deferral: %+v", deferral)
				}
			}
			if crossing {
				f.seed(func(d *issue.Document) {
					for i := range d.Ledger.Attempts {
						a := &d.Ledger.Attempts[i]
						if a.Started.Equal(reviewer.Started) {
							a.Cost += 4
						}
					}
				})
			}
			f.replanStep(decide.ActWait)
			merged := mergeCeilingFix(f, "")
			if next := f.next(); next.Kind != decide.ActWait || next.WaitStage != "Waiting for build" {
				t.Fatalf("fix is merged but the old build is running: %+v", next)
			}
			f.restartReplan()
			f.s.setBuildCommit(merged)
			next := f.next()
			if got := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)); got != head || len(h.specs) != 5 {
				t.Fatalf("waiting moved the head to %s or started other models (%d calls)", got, len(h.specs))
			}
			if faultAlone {
				if next.Kind != decide.ActRebase || next.Recovery {
					t.Fatalf("fault alone did not leave the prerequisite rebase due: %+v", next)
				}
				f.replanStep(decide.ActRebase)
				f.s.config().Limits.ReviewRounds = 1
				next = f.next()
				if next.Kind != decide.ActReview || next.Recovery != crossing {
					t.Fatalf("fault alone did not resume review: %+v", next)
				}
				rejection := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("beta", 1, issue.GroundDoneWhen, 0))
				h.results = append(h.results, rejection, jobstest.ConfirmReview(rejection))
				f.replanStep(decide.ActReview)
				if next := f.next(); crossing {
					if next.Kind != decide.ActEscalate || next.Statement.Cause != ledger.CauseCeiling {
						t.Fatalf("another stop after ceiling recovery did not require a hold: %+v", next)
					}
					f.replanStep(decide.ActEscalate)
					assertHeld(t, f)
				} else {
					if next.Kind != decide.ActTriage || next.Restricted || next.Recovery {
						t.Fatalf("another stop after ordinary recovery did not get ordinary triage: %+v", next)
					}
					assertNotHeld(t, f)
				}
			} else if next.Kind != decide.ActTriage || !next.Restricted || !strings.Contains(next.Reason, "two outcomes") {
				t.Fatalf("fault and scope evidence did not lead to restricted triage: %+v", next)
			} else {
				h.results = append(h.results, `{"action":"maintainer","reason":"The remaining decision needs authority."}`)
				f.replanStep(decide.ActTriage)
				briefHas(t, h.specs[5].Brief, []string{"One restricted scope decision", "Parse alpha", "Store beta"}, []string{"Choose from retry"})
				f.replanStep(decide.ActEscalate)
				assertHeld(t, f)
			}
		})
	}
}

// An interrupted grant remains charged and spent after a restart. Dropping
// the saved review assessment must never start a second model turn.
func TestEarlyReviewedScopeRestartDuringDiagnosis(t *testing.T) {
	f, h := reviewedScopeFixture(t, false, false, 5, 20)
	act := f.next()
	if act.Kind != decide.ActDiagnose {
		t.Fatalf("next = %+v, want early diagnosis", act)
	}
	at := time.Now()
	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	a := ledger.Attempt{
		Role:             config.RoleDiagnoser,
		Started:          at,
		Cost:             0.5,
		CeilingDiagnosis: &ledger.CeilingDiagnosis{Early: true, Scope: o.EarlyScope},
	}
	if err := spend.For(f.s.store, 7).Grant(a, f.s.config().Limits, jobs.GrantFacts{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.store.Update(7, func(d *issue.Document) bool {
		return d.Suspend([]time.Time{at}, issue.SuspendedJob{Kind: "diagnosis", Expected: o.PR.Head.SHA}, nil)
	}); err != nil {
		t.Fatal(err)
	}
	f.restartReplan()
	f.must()
	f.s.inflight.Wait()
	rec := f.lastAttempt(config.RoleDiagnoser)
	if got := f.next(); got.Kind != decide.ActPlanStop || len(h.specs) != 4 || rec.Outcome != ledger.OutcomeStopped || rec.Cost != 0.5 {
		t.Fatalf("after restart next = %+v, calls %d, grant %+v", got, len(h.specs), rec)
	}
}

// A saved non-early result stays with its original grant and action list.
// Changing the source while that grant is suspended invalidates the answer.
func TestSwitchResumesReviewedDiagnosis(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ceiling    float64
		before     decide.ActionKind
		after      decide.ActionKind
		staleScope bool
	}{
		{"ordinary stop", 10, decide.ActEscalate, decide.ActEscalate, false},
		{"ceiling stop", 2, decide.ActDiagnose, decide.ActDiagnose, false},
		{"charge crosses ceiling", 3, decide.ActEscalate, decide.ActDiagnose, false},
		{"changed binding", 10, decide.ActEscalate, decide.ActEscalate, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := reviewedScopeFixture(t, true, true, tc.ceiling, 20)
			f.record(append(f.ledger(), decidetest.TriageRow(ledger.Triage{Action: ledger.TriageMaintainer, Reason: "The author cannot settle the rejecting review."}))...)
			f.add(github.Issue{Number: 41, Title: "Fix the review loop", Labels: labelsNamed("kindling", "bug")})
			const keep = `"scope_verdict":"keep","scope_reason":"The small diff and carried blocker still concern one outcome, despite the review cost."`
			answer := `{"action":"existing","reason":"The linked work resolves the stop.","blocked_by":[41],"affected_attempts":[],` + keep + `}`
			if tc.before == decide.ActDiagnose {
				checker := f.lastAttempt(config.RoleChecker)
				answer = fmt.Sprintf(`{"action":"seter","reason":"The checker misreads the delivery.","blocked_by":[41],"affected_attempts":[%q],"fix_action":"existing","component":"control-plane",%s}`,
					checker.Started.Format(time.RFC3339Nano), keep)
			}
			h.results = append(h.results, answer)
			h.scripts = []string{"", "", "", "", holdChild}
			if next := f.next(); next.Kind != tc.before {
				t.Fatalf("before switch next = %+v, want non-early %s", next, tc.before)
			}
			before := f.document().Ledger
			f.drainWork()
			t.Cleanup(f.s.inflight.Wait)
			if err := f.reconcile(); err != nil {
				t.Fatal(err)
			}
			work := f.s.ws.IssueWorktree(7)
			waitSwitchMarker(t, work, "ready")
			f.s.Drain()
			releaseSwitchChild(t, work)
			f.s.inflight.Wait()
			saved := assertSuspended(t, f, before).Attempt
			if saved.Role != config.RoleDiagnoser || saved.Cost <= 0 || saved.Statement == nil ||
				saved.CeilingDiagnosis == nil || saved.CeilingDiagnosis.Scope == nil {
				t.Fatalf("expected a charged reviewed diagnosis, got %+v", saved)
			}
			expectedOutcome := ledger.OutcomeDone
			if tc.staleScope {
				f.edit(func(st *githubtest.State) { st.Issue.Body = "The source scope changed while suspended." })
				expectedOutcome = ledger.OutcomeStopped
			}
			f.restartReplan()
			f.replanStep(tc.after)
			doc := f.document()
			rec := f.lastAttempt(config.RoleDiagnoser)
			if doc.Suspended != nil || len(doc.Running) != 0 || len(doc.Ledger.Attempts) != len(before.Attempts)+1 ||
				len(h.specs) != 5 || !rec.Started.Equal(saved.Started) || rec.Cost != saved.Cost ||
				rec.Purpose != saved.Purpose || rec.Outcome != expectedOutcome || rec.Statement == nil || *rec.Statement != *saved.Statement {
				t.Fatalf("diagnosis settled incorrectly after switch: %+v, calls %d", rec, len(h.specs))
			}
			if tc.staleScope {
				if !doc.Ledger.DiagnosisSpent() || rec.Triage != nil {
					t.Fatalf("stale diagnosis did not spend its grant without a decision: %+v", rec)
				}
				f.replanStep(decide.ActEscalate)
				assertHeld(t, f)
				if len(h.specs) != 5 {
					t.Fatal("stale diagnosis bought another model call")
				}
				return
			}
			if rec.Triage == nil || rec.Triage.Action != ledger.TriageExisting {
				t.Fatalf("original answer was not applied: %+v", rec)
			}
			f.replanStep(decide.ActUnblock)
			f.replanStep(decide.ActWait)
			assertNotHeld(t, f)
		})
	}
}
