package control

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// A report link supplied by a model cannot be promoted to a completion.
// The spike's actual report line follows the entire investigation summary.
func TestLegacyCompletionIgnoresReportLinksInProse(t *testing.T) {
	for _, name := range []string{"met", "obsolete", "spike"} {
		t.Run(name, func(t *testing.T) {
			const prose = "[Report](https://github.com/o/r/blob/main/docs/spikes/7-report.md) merged in #9000."
			var f *fixture
			var c ledger.Completion
			marker := legacyMarker(issue.KindClosing, "{}")
			var body string
			switch name {
			case "met":
				f = newFiling(t)
				a := metAttempt()
				a.Met.Account += "\n\n" + prose
				f.record(a)
				body, c.Decision = publish.MetClosingBody(&a), a.Started
			case "obsolete":
				f, _ = closureFixture(t, moveQueueRequirements(), false)
				f.replanStep(decide.ActTriage)
				f.replanStep(decide.ActAssessClosure)
				decision, _ := (observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Ledger: f.document().Ledger}}}).PendingClosure()
				c.Decision = decision.Started
				f.seed(func(d *issue.Document) { d.MovedRequirements = &issue.Closing{Moved: []int{30}} })
				marker, body = issue.KeyMarker(issue.KindClosing, "obsolete"), "**Closing as not planned.**\n\nA replacement exists.\n\n"+prose
			case "spike":
				f = newFiling(t, "kind/spike")
				a := decidetest.DoneRow(config.RoleInvestigator, decidetest.WithHead("h1"), decidetest.WithStarted(time.Now()),
					decidetest.WithDetail("Read the old report.\n\n"+prose))
				a.Answer, a.Report = "answered", "docs/spikes/7-report.md"
				mergedDesign(f, a)
				c.PR = 70
				body = fmt.Sprintf("**Investigation answered.** %s\n\n[Report](https://github.com/o/r/blob/main/%s) merged in #70.\n", a.Detail, a.Report)
			}
			account := issue.Display{Destination: 7, Marker: marker, Body: body}
			f.edit(func(st *githubtest.State) {
				st.SetIssueState(7, "closed", "completed")
				account.SetAddress(st.AddComment(7, "me", account.Text()))
			})
			f.seed(func(d *issue.Document) { d.Closing = &account })
			f.s.setSlots(0)
			f.reopenIssue()
			f.must()
			l := f.document().Ledger
			if f.state().Issue.State != "open" || !l.HasCompletion(c) || l.CompletedPR(71) {
				t.Fatalf("legacy account recorded the wrong completion: %s, writes %v", f.outcomes(), f.state().Writes)
			}
		})
	}
}

// Recovery of an unlanded legacy close must reuse the published comment,
// including a POST whose address was lost just before upgrading.
func TestLegacyClosingPublicationReusesComment(t *testing.T) {
	for _, kind := range []string{"merge", "met", "obsolete"} {
		for _, address := range []string{"saved address", "lost address"} {
			t.Run(kind+"/"+address, func(t *testing.T) {
				var f *fixture
				var c ledger.Completion
				marker := legacyMarker(issue.KindClosing, "{}")
				var body string
				switch kind {
				case "merge":
					f = newFiling(t)
					mergedDesign(f)
					body, c.PR = "The pull request merged in #70 and creates no issues.", 70
				case "met":
					f = newFiling(t)
					a := metAttempt()
					f.record(a)
					body, c.Decision = publish.MetClosingBody(&a), a.Started
				case "obsolete":
					f, _ = closureFixture(t, moveQueueRequirements(), false)
					f.replanStep(decide.ActTriage)
					f.replanStep(decide.ActAssessClosure)
					decision, _ := (observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Ledger: f.document().Ledger}}}).PendingClosure()
					c.Decision = decision.Started
					f.seed(func(d *issue.Document) { d.MovedRequirements = &issue.Closing{Moved: []int{30}} })
					marker, body = issue.KeyMarker(issue.KindClosing, "obsolete"), "**Closing as not planned.**\n\nThe requirements go elsewhere."
				}
				account := issue.Display{Destination: 7, Marker: marker, Body: body}
				var id int64
				f.edit(func(st *githubtest.State) {
					posted := st.AddComment(7, "me", account.Text())
					id = posted.ID
					if address == "saved address" {
						account.SetAddress(posted)
					} else {
						account.Pending = true
					}
				})
				f.seed(func(d *issue.Document) { d.Closing = &account })
				f.restartReplan()
				f.must()
				accounts := f.closings()
				doc := f.document()
				if f.state().Issue.State != "closed" || !doc.Ledger.HasCompletion(c) || len(accounts) != 1 ||
					doc.Closing.ID != id || !strings.Contains(accounts[0], issue.KeyMarker(issue.KindClosing, c.Key())) {
					t.Fatalf("legacy close did not reuse its comment: %q, writes %v", accounts, f.state().Writes)
				}
			})
		}
	}
}

func metAttempt() ledger.Attempt {
	return ledger.Attempt{
		Role: config.RolePlanner, Outcome: ledger.OutcomeMet, Started: time.Now(),
		Met: &ledger.MetEvidence{Account: "The default branch already reports retries.", Refs: []string{"a.txt"}},
	}
}

// Every completion must end its own cycle and leave the reopened issue
// eligible for that role's ordinary first step.
func TestIssueCompletionRespectsReopening(t *testing.T) {
	for _, tc := range []struct {
		name  string
		label string
		role  string
		after decide.ActionKind
	}{
		{name: "merged task", role: config.RoleImplementer, after: decide.ActPlan},
		{name: "merged design", label: "kind/design", role: config.RoleDesigner, after: decide.ActImplement},
		{name: "merged spike", label: "kind/spike", role: config.RoleInvestigator, after: decide.ActImplement},
		{name: "obsolete", after: decide.ActPlan},
		{name: "met", after: decide.ActPlan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *fixture
			var c ledger.Completion
			switch tc.name {
			case "obsolete":
				f, _ = closureFixture(t, moveQueueRequirements(), false)
				f.replanStep(decide.ActTriage)
				f.replanStep(decide.ActAssessClosure)
				o, err := f.s.reader.Read(t.Context(), 7)
				if err != nil {
					t.Fatal(err)
				}
				decision, _ := o.PendingClosure()
				c.Decision = decision.Started
				f.s.setSlots(0)
				requireNext(t, f, decide.ActApplyClosure)
			case "met":
				f = newFiling(t)
				a := metAttempt()
				c.Decision = a.Started
				f.record(a)
				requireNext(t, f, decide.ActCloseMet)
			default:
				f = newFiling(t, tc.label)
				a := decidetest.DoneRow(tc.role, decidetest.WithHead("h1"), decidetest.WithStarted(time.Now()))
				a.Answer, a.Report = "answered", "docs/spikes/7-queue.md"
				mergedDesign(f, a)
				c.PR = f.state().PR.Number
				switch tc.role {
				case config.RoleDesigner:
					f.postDrafts(a.Started)
					requireNext(t, f, decide.ActFileDrafts)
				case config.RoleInvestigator:
					requireNext(t, f, decide.ActGroom)
				default:
					requireNext(t, f, decide.ActFileDrafts)
				}
			}
			f.must()
			doc := f.document()
			if f.state().Issue.State != "closed" || doc.Completing != nil || !doc.Ledger.HasCompletion(c) {
				t.Fatalf("closure did not settle: state %s, ledger %s, writes %v", f.state().Issue.State, f.outcomes(), f.state().Writes)
			}
			f.reopenIssue()
			before := f.writes("PATCH issues/7")
			f.must()
			f.must()
			if st := f.state(); st.Issue.State != "open" || f.writes("PATCH issues/7") != before {
				t.Fatalf("reconcile closed the reopened issue: %s, writes %v", st.Issue.State, st.Writes)
			}
			requireNext(t, f, tc.after)
		})
	}
}

// A failed close must retry. A lost response must settle even after a
// restart, including when a maintainer already reopened the issue.
func TestRecoverIssueCompletionAfterCloseFailure(t *testing.T) {
	for _, name := range []string{"failed close", "lost response", "lost response and reopened"} {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t, "kindling")
			a := metAttempt()
			f.record(a)
			f.edit(func(st *githubtest.State) {
				st.Issue.User.Login, st.ListGraph = "me", true
				st.FailOn, st.Lost = "close issues/7", name != "failed close"
			})
			if err := f.reconcile(); err == nil {
				t.Fatal("injected close failure passed")
			}
			if d := f.document(); d.Completing == nil || d.Ledger.HasCompletion(ledger.Completion{Decision: a.Started}) {
				t.Fatalf("failed request did not leave a pending close: %+v", d.Completing)
			}
			if name == "lost response and reopened" {
				f.reopenIssue()
			}
			f.restartReplan()
			if err := f.reconcileRecovery(); err != nil {
				t.Fatal(err)
			}
			state, writes := "closed", 1
			switch name {
			case "failed close":
				writes = 2
			case "lost response and reopened":
				state = "open"
			}
			if st := f.state(); st.Issue.State != state || f.writes("PATCH issues/7") != writes || len(f.closings()) != 1 {
				t.Fatalf("after recovery: state %s, writes %v, closing accounts %v", st.Issue.State, st.Writes, f.closings())
			}
			if d := f.document(); d.Completing != nil || !d.Ledger.HasCompletion(ledger.Completion{Decision: a.Started}) {
				t.Fatal("recovery did not record the completion")
			}
			if state == "closed" {
				f.reopenIssue()
			}
			f.must()
			if f.state().Issue.State != "open" || f.writes("PATCH issues/7") != writes {
				t.Fatal("settled completion closed a later reopen")
			}
		})
	}
}

// A failed event read cannot arm a close or turn a lost response into a
// second close. Keep the intent until the reopen count is available again.
func TestIssueCompletionRequiresReopenEvents(t *testing.T) {
	f := newFiling(t)
	f.record(metAttempt())
	f.edit(func(st *githubtest.State) { st.FailOn = "GET issues/7/events" })
	if err := f.reconcile(); err == nil || f.document().Completing != nil || len(f.closings()) != 0 {
		t.Fatal("staged a close without reading the reopen count")
	}
	f.edit(func(st *githubtest.State) { st.FailOn, st.Lost = "close issues/7", true })
	if err := f.reconcile(); err == nil || f.state().Issue.State != "closed" {
		t.Fatal("close did not land with a lost response")
	}
	f.reopenIssue()
	f.edit(func(st *githubtest.State) { st.FailOn = "GET issues/7/events" })
	if err := f.reconcile(); err == nil || f.document().Completing == nil || f.writes("PATCH issues/7") != 1 {
		t.Fatal("recovery advanced without reading the reopen count")
	}
	f.must()
	if st := f.state(); st.Issue.State != "open" || f.writes("PATCH issues/7") != 1 {
		t.Fatalf("recovery closed the issue again: %s, writes %v", st.Issue.State, st.Writes)
	}
}

// The old close cannot stand for a later PR. The earlier reopen also cannot
// count as proof that the later close succeeded.
func TestIssueCompletionFilesMergeAfterEarlierClose(t *testing.T) {
	for _, closed := range []bool{false, true} {
		name := "open with a failed close"
		if closed {
			name = "manually closed before filing"
		}
		t.Run(name, func(t *testing.T) {
			f := newFiling(t)
			f.record(metAttempt())
			f.must()
			f.reopenIssue()
			a := decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("h1"), decidetest.WithStarted(time.Now()))
			pr := githubtest.OpenPR(a.Head, false)
			pr.State, pr.Merged, pr.Head.Ref = "closed", true, issue.BranchName(7)
			f.edit(func(st *githubtest.State) { st.PR = pr })
			f.seed(func(d *issue.Document) { d.Ledger.Attempts = append(d.Ledger.Attempts, a) })
			f.postDrafts(a.Started, filingtest.LeaseDraft())
			if closed {
				f.closeBeforeFiling()
				if err := f.reconcileRecovery(); err != nil {
					t.Fatal(err)
				}
			} else {
				f.edit(func(st *githubtest.State) { st.FailOn = "close issues/7" })
				if err := f.reconcile(); err == nil || f.state().Issue.State != "open" {
					t.Fatalf("wanted failed close with no effect, got %v and state %s", err, f.state().Issue.State)
				}
				f.restartReplan()
				f.must()
			}
			accounts := f.closings()
			if d := f.document(); !d.Ledger.CompletedPR(pr.Number) || f.state().Issue.State != "closed" ||
				len(f.created()) != 1 || len(accounts) != 2 ||
				!strings.Contains(accounts[0], "already meets") || !strings.Contains(accounts[1], "merged in #70") {
				t.Fatalf("later merge did not file and close independently: %s, writes %v, accounts %q", f.outcomes(), f.state().Writes, accounts)
			}
		})
	}
}

// A completed delivery's remaining branch, replan and drafts cannot become
// active work again. GitHub dependencies still get their usual wait.
func TestReopenedMergeStartsFreshAndChecksBlockers(t *testing.T) {
	f := newFiling(t, issue.LabelNoPlan)
	head := f.repo.Commit(issue.BranchName(7), map[string]string{"delivered": "old work"}, "Deliver the old change")
	started := time.Now().Add(-time.Minute)
	pl := issue.Plan{Started: started, Text: "Old guidance"}
	d := decidetest.TriageRow(ledger.Triage{Action: ledger.TriageChange, PRDisposition: ledger.PrKeep}, decidetest.WithStarted(started.Add(-time.Minute)))
	d.TriageTarget = &ledger.TriageTarget{PR: 70}
	mergedDesign(f, d,
		ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeReplanned, Replan: &ledger.ReplanCompletion{TriageStarted: d.Started}},
		decidetest.DoneRow(config.RolePlanner, decidetest.WithStarted(started)),
		decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead(head), decidetest.WithStarted(started.Add(time.Second))))
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
	f.seed(func(d *issue.Document) {
		issue.AddRecord(&d.Plans, pl, 7, issue.KeyMarker(issue.KindPlan, ledger.TimeKey(started)), renderPlan(pl))
	})
	f.postDrafts(started.Add(time.Second), filingtest.LeaseDraft())
	f.must()
	f.reopenIssue()
	o, err := f.s.reader.Read(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if o.PR != nil || o.BranchHead != head || o.Plan != nil || o.Replan != nil || len(o.FollowUps) != 0 {
		t.Fatalf("previous delivery is still active: PR %v, branch %q, plan %v, replan %v, drafts %v", o.PR, o.BranchHead, o.Plan, o.Replan, o.FollowUps)
	}
	requireNext(t, f, decide.ActImplement)
	f.add(github.Issue{Number: 9, Title: "New dependency"})
	f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{7: {9}} })
	requireNext(t, f, decide.ActWait)
}

// A clock correction can reverse timestamps across a completion. A later
// planner row alone also cannot make a stored plan from the old cycle current.
func TestReopenedPlanFollowsLedgerOrder(t *testing.T) {
	start := time.Date(2026, time.December, 1, 9, 0, 0, 0, time.UTC)
	oldPlan := issue.Plan{Started: start.Add(2 * time.Hour), Text: "Old guidance"}
	newPlan := issue.Plan{Started: start, Text: "New guidance"}
	oldPlanner := decidetest.DoneRow(config.RolePlanner, decidetest.WithStarted(oldPlan.Started))
	newPlanner := decidetest.DoneRow(config.RolePlanner, decidetest.WithStarted(newPlan.Started))
	earlyCompletion := ledger.Attempt{
		Role: ledger.RoleKindling, Outcome: ledger.OutcomeCompleted, Completion: &ledger.Completion{PR: 70}, Started: start.Add(time.Hour),
	}
	lateCompletion := earlyCompletion
	lateCompletion.Started = start.Add(3 * time.Hour)

	tests := []struct {
		name     string
		attempts []ledger.Attempt
		plans    []issue.Plan
		wantPlan *issue.Plan
		wantNext decide.ActionKind
	}{
		{
			name:     "completion retires a plan with a later timestamp",
			attempts: []ledger.Attempt{oldPlanner, earlyCompletion},
			plans:    []issue.Plan{oldPlan},
			wantNext: decide.ActPlan,
		},
		{
			name:     "a new plan with an earlier timestamp stays current",
			attempts: []ledger.Attempt{oldPlanner, lateCompletion, newPlanner},
			plans:    []issue.Plan{oldPlan, newPlan},
			wantPlan: &newPlan,
			wantNext: decide.ActImplement,
		},
		{
			name:     "a planner row without its plan leaves the old plan retired",
			attempts: []ledger.Attempt{oldPlanner, earlyCompletion, newPlanner},
			plans:    []issue.Plan{oldPlan},
			wantNext: decide.ActPlan,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFiling(t)
			f.record(tt.attempts...)
			f.seed(func(d *issue.Document) {
				for _, p := range tt.plans {
					issue.AddRecord(&d.Plans, p, 7, issue.KeyMarker(issue.KindPlan, ledger.TimeKey(p.Started)), renderPlan(p))
				}
			})
			o, err := f.s.reader.Read(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantPlan == nil {
				if o.Plan != nil {
					t.Fatalf("observed plan = %+v, want none", o.Plan)
				}
			} else if o.Plan == nil || *o.Plan != *tt.wantPlan {
				t.Fatalf("observed plan = %+v, want %+v", o.Plan, tt.wantPlan)
			}
			requireNext(t, f, tt.wantNext)
		})
	}
}

// An old closing account still establishes completion when a reopen event
// proves the issue was closed before the first pass with the new store format.
func TestLegacyIssueCompletionSurvivesReopen(t *testing.T) {
	for _, name := range []string{"merge", "obsolete", "met"} {
		t.Run(name, func(t *testing.T) {
			var f *fixture
			marker := legacyMarker(issue.KindClosing, "{}")
			body, reason := "The pull request merged in #70 and creates no issues.", "completed"
			var c ledger.Completion
			switch name {
			case "obsolete":
				f, _ = closureFixture(t, moveQueueRequirements(), false)
				f.replanStep(decide.ActTriage)
				f.replanStep(decide.ActAssessClosure)
				doc := f.document()
				decision, _ := (observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Ledger: doc.Ledger}}}).PendingClosure()
				c.Decision = decision.Started
				f.s.setSlots(0)
				f.seed(func(d *issue.Document) { d.MovedRequirements = &issue.Closing{Moved: []int{30}} })
				marker, body, reason = issue.KeyMarker(issue.KindClosing, "obsolete"), "**Closing as not planned.**", "not_planned"
			case "met":
				f = newFiling(t)
				a := metAttempt()
				f.record(a)
				c.Decision, body = a.Started, publish.MetClosingBody(&a)
			default:
				f = newFiling(t)
				mergedDesign(f)
				c.PR = 70
			}
			account := issue.Display{Destination: 7, Marker: marker, Body: body}
			f.edit(func(st *githubtest.State) {
				st.SetIssueState(7, "closed", reason)
				account.SetAddress(st.AddComment(7, "me", account.Text()))
			})
			f.seed(func(d *issue.Document) { d.Closing = &account })
			f.reopenIssue()
			f.restartReplan()
			f.must()
			f.must()
			if f.state().Issue.State != "open" || f.writes("PATCH issues/7") != 0 || !f.document().Ledger.HasCompletion(c) {
				t.Fatalf("legacy completion did not settle: %s, writes %v", f.outcomes(), f.state().Writes)
			}
			requireNext(t, f, decide.ActPlan)
		})
	}
}

// A legacy met comment still in the display slot cannot stand for a later
// decision, even if both attempts reported the same evidence.
func TestLegacyClosedMetAccountDoesNotCompleteLaterDecision(t *testing.T) {
	f := newFiling(t)
	prior := metAttempt()
	prior.Started = prior.Started.Add(-time.Minute)
	prior.Met.Closed = true
	f.record(prior)
	account := issue.Display{Destination: 7, Marker: legacyMarker(issue.KindClosing, "{}"), Body: publish.MetClosingBody(&prior)}
	f.edit(func(st *githubtest.State) {
		st.SetIssueState(7, "closed", "completed")
		account.SetAddress(st.AddComment(7, "me", account.Text()))
	})
	f.seed(func(d *issue.Document) { d.Closing = &account })
	f.reopenIssue()
	requireNext(t, f, decide.ActPlan)

	next := metAttempt()
	f.record(prior, next)
	f.must()
	if f.state().Issue.State != "closed" || f.writes("PATCH issues/7") != 1 || len(f.closings()) != 2 ||
		!f.document().Ledger.HasCompletion(ledger.Completion{Decision: next.Started}) {
		t.Fatalf("later decision did not close the issue independently: %s, writes %v", f.outcomes(), f.state().Writes)
	}
}
