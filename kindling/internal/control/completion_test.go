package control

import (
	"context"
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

func metAttempt() ledger.Attempt {
	return ledger.Attempt{
		Role:    config.RolePlanner,
		Outcome: ledger.OutcomeMet,
		Started: time.Now(),
		Met:     &ledger.MetEvidence{Account: "The default branch already reports retries.", Refs: []string{"a.txt"}},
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
	for _, name := range []string{"failed close", "lost response"} {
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
			f.restartReplan()
			if err := f.reconcileRecovery(); err != nil {
				t.Fatal(err)
			}
			writes := 1
			if name == "failed close" {
				writes = 2
			}
			if st := f.state(); st.Issue.State != "closed" || f.writes("PATCH issues/7") != writes || len(f.closings()) != 1 {
				t.Fatalf("after recovery: state %s, writes %v, closing accounts %v", st.Issue.State, st.Writes, f.closings())
			}
			if d := f.document(); d.Completing != nil || !d.Ledger.HasCompletion(ledger.Completion{Decision: a.Started}) {
				t.Fatal("recovery did not record the completion")
			}
			f.reopenIssue()
			f.must()
			if f.state().Issue.State != "open" || f.writes("PATCH issues/7") != writes {
				t.Fatal("settled completion closed a later reopen")
			}
		})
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
