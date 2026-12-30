package control

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func subIssue(n int, state, reason string) github.Issue {
	return github.Issue{ID: int64(n), Number: n, Title: fmt.Sprintf("part %d", n), State: state, StateReason: reason}
}

// subIssues makes issue 7 an epic with the given sub-issues.
func (f *fixture) subIssues(subs ...github.Issue) {
	f.edit(func(st *githubtest.State) {
		st.Issue.Type = typed(issue.TypeEpic)
		st.Issue.User.Login = "me"
		st.SubIssues = map[int][]github.Issue{7: subs}
	})
}

func (f *fixture) other(i github.Issue, parent int, blockers ...github.Issue) {
	f.edit(func(st *githubtest.State) {
		if st.Others == nil {
			st.Others = map[int]githubtest.OtherIssue{}
		}
		st.Others[i.Number] = githubtest.OtherIssue{Issue: i, Parent: parent, Blockers: blockers}
	})
}

// closingComment posts a closing marker on issue n as author.
func (f *fixture) closingComment(n int, author string, moved ...int) {
	f.t.Helper()
	marker, err := issue.EncodeMarker(issue.KindClosing, issue.Closing{Moved: moved})
	if err != nil {
		f.t.Fatal(err)
	}
	f.edit(func(st *githubtest.State) { st.AddComment(n, author, "Its requirements moved.\n\n"+marker) })
}

func (f *fixture) closings() []string {
	var found []string
	for _, c := range f.state().Comments[7] {
		if strings.Contains(c.Body, issue.MarkerPrefix(issue.KindClosing)) {
			found = append(found, c.Body)
		}
	}
	return found
}

// A parent, an epic with sub-issues, is never planned or implemented, whatever it carries
// and whichever of its sub-issues are open. An implementation that recognises a
// parent only while one is open would plan it once they all closed, which the
// closing test covers.
func TestParentIsNeverWorked(t *testing.T) {
	f := newFixture(t, "kind/task")
	f.subIssues(subIssue(8, "open", ""), subIssue(9, "closed", "completed"))

	act := f.next()
	f.must()

	if act.kind != actWait || !strings.Contains(act.reason, "1 of 2") {
		t.Errorf("next = %v %q, want a wait on 1 of 2 sub-issues closed", act.kind, act.reason)
	}
	if w := f.state().Writes; len(w) != 0 {
		t.Errorf("reconcile wrote %q for a parent that waits", w)
	}
}

func TestParentClosesOnceWhenEverySubIssueCompletes(t *testing.T) {
	f := newFixture(t, "kind/task")
	f.subIssues(subIssue(8, "open", ""), subIssue(9, "closed", "completed"))
	f.must()
	if w := f.state().Writes; len(w) != 0 {
		t.Fatalf("closed or wrote %q while a sub-issue is open", w)
	}

	// The close is the second write, after the comment.
	f.subIssues(subIssue(8, "closed", "completed"), subIssue(9, "closed", "completed"))
	f.edit(func(st *githubtest.State) { st.FailAt = 2 })
	if err := f.reconcile(); err == nil {
		t.Fatal("the failed close was not reported")
	}
	f.must()
	f.must()

	st := f.state()
	if !slices.Equal(st.Writes, []string{"POST issues/7/comments", "PATCH issues/7", "PATCH issues/7"}) {
		t.Errorf("writes = %q, want one comment, the failed close and one close", st.Writes)
	}
	if c := f.closings(); len(c) != 1 || !strings.Contains(c[0], "#8") || !strings.Contains(c[0], "#9") {
		t.Errorf("closing comments = %q, want one naming #8 and #9", c)
	}
	if st.Issue.State != "closed" || st.Issue.StateReason != "completed" {
		t.Errorf("issue is %s as %q, want closed as completed", st.Issue.State, st.Issue.StateReason)
	}
}

// Reject both the old dropped-child escalation and the wait on destinations
// outside the epic. A nested epic closes before its own parent for every reason.
func TestNestedEpicsCloseForEveryChildReason(t *testing.T) {
	for _, reason := range []string{"completed", "not_planned", "duplicate", ""} {
		t.Run(reason, func(t *testing.T) {
			f := newFixture(t, "kind/task")
			f.subIssues(subIssue(8, "open", ""))
			child := subIssue(8, "open", "")
			child.Type = typed(issue.TypeEpic)
			child.User.Login = "me"
			f.other(child, 7)
			f.other(subIssue(12, "open", ""), 0)
			f.closingComment(9, "a", 12)
			f.edit(func(st *githubtest.State) {
				st.SubIssues[8] = []github.Issue{subIssue(9, "closed", reason)}
				st.SubIssues[7] = []github.Issue{child}
			})
			f.must()
			if f.state().Issue.State != "open" {
				t.Fatal("outer epic closed before its direct child")
			}
			ctx := context.Background()
			if err := f.s.reconcile(ctx, 8); err != nil {
				t.Fatal(err)
			}
			if !f.s.queued(7) {
				t.Fatal("closing the inner epic did not queue its parent")
			}
			f.must()
			f.must()
			if err := f.s.reconcile(ctx, 8); err != nil {
				t.Fatal(err)
			}
			st := f.state()
			if st.View(8).State != "closed" || st.Issue.State != "closed" || st.View(12).State != "open" {
				t.Fatalf("unexpected states: inner = %s, outer = %s, destination = %s", st.View(8).State, st.Issue.State, st.View(12).State)
			}
			if !slices.Equal(st.Writes, []string{"POST issues/8/comments", "PATCH issues/8", "POST issues/7/comments", "PATCH issues/7"}) {
				t.Fatalf("closures not ordered exactly once: %v", st.Writes)
			}
		})
	}
}

func TestParentRequiresCompleteNonemptyMembership(t *testing.T) {
	for _, tc := range []struct {
		name  string
		total int
		subs  []github.Issue
	}{
		{"empty", 0, nil},
		{"missing", 2, []github.Issue{subIssue(8, "closed", "completed")}},
		{"duplicate", 2, []github.Issue{subIssue(8, "closed", ""), subIssue(8, "closed", "")}},
		{"unknown state", 1, []github.Issue{subIssue(8, "", "")}},
		{"open", 1, []github.Issue{subIssue(8, "open", "")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "kind/task")
			f.subIssues(tc.subs...)
			f.edit(func(st *githubtest.State) { st.Issue.SubIssues.Total = tc.total })
			f.must()
			if f.state().Issue.State != "open" || len(f.state().Writes) != 0 {
				t.Fatalf("parent closed with %s membership: %v", tc.name, f.state().Writes)
			}
		})
	}
}

// Issue numbers are scoped to their repositories. Two distinct closed
// children with the same number still constitute a complete membership.
func TestParentClosesWithCrossRepositoryChildren(t *testing.T) {
	f := newFixture(t, "kind/task")
	local := subIssue(8, "closed", "completed")
	external := subIssue(8, "closed", "not_planned")
	external.ID = 8000
	external.RepositoryURL = "https://api.github.com/repos/other/repo"
	f.subIssues(local, external)
	f.must()
	if f.state().Issue.State != "closed" {
		t.Fatal("distinct children with the same issue number prevented closure")
	}
	if comments := f.closings(); len(comments) != 1 || !strings.Contains(comments[0], "other/repo#8") {
		t.Fatalf("closing account did not identify the external child: %v", comments)
	}
}

// Blockers of an epic govern its work, while a hold or loss of admission
// still prevents closure even when every child has closed.
func TestParentClosureRespectsHoldAndAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, label, author string
		closes              bool
	}{
		{"blocked", "", "me", true},
		{"held", issue.LabelActionNeeded, "me", false},
		{"skipped", "kindling/skip", "me", false},
		{"untrusted", "", "stranger", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "kind/task")
			f.subIssues(subIssue(8, "closed", "not_planned"))
			f.other(subIssue(9, "open", ""), 0)
			f.s.config().Issues.Exclude = []string{"kindling/skip"}
			f.edit(func(st *githubtest.State) {
				st.ListGraph = true
				st.Blockers = []github.Issue{subIssue(9, "open", "")}
				st.Issue.User.Login = tc.author
				if tc.label != "" {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: tc.label})
				}
			})
			if claimed, err := f.s.store.ClaimEpic(7, 0, ""); err != nil || !claimed {
				t.Fatalf("initial claim = %t, %v", claimed, err)
			}
			f.reopenStore()
			f.s.resync(context.Background())
			if !f.s.queued(7) {
				t.Fatal("resync lost the open epic's close claim")
			}
			f.must()
			if closed := f.state().Issue.State == "closed"; closed != tc.closes {
				t.Fatalf("closed = %t, want %t", closed, tc.closes)
			}
			m, err := f.s.store.Membership()
			if err != nil || m.Joined[7] {
				t.Fatalf("claim survived reconciliation: %v, %v", m.Joined, err)
			}
		})
	}
}

// Reject a close retry that trusts the earlier all-closed read after its
// claim survived a failed write and a maintainer adds an open child.
func TestParentRefreshesMembershipUnderRecoveredClaim(t *testing.T) {
	f := newFixture(t, "kind/task")
	f.subIssues(subIssue(8, "closed", "completed"))
	f.edit(func(st *githubtest.State) { st.FailAt = 2 })
	if err := f.reconcile(); err == nil {
		t.Fatal("expected close failure")
	}
	f.reopenStore()
	f.subIssues(subIssue(8, "closed", "completed"), subIssue(9, "open", ""))
	f.must()
	if f.state().Issue.State != "open" {
		t.Fatal("closed with a newly open member")
	}
	m, err := f.s.store.Membership()
	if err != nil || m.Joined[7] {
		t.Fatalf("claim after discovering open child: %v, %v", m.Joined, err)
	}
}

// A successful close whose response was lost must settle the claim after a
// restart, even though the epic is no longer listed among open issues.
func TestParentRecoversLostCloseResponse(t *testing.T) {
	f := newFixture(t, "kind/task")
	f.subIssues(subIssue(8, "closed", "duplicate"))
	f.edit(func(st *githubtest.State) {
		st.FailOn, st.Lost = "close issues/7", true
		st.ListGraph = true
	})
	if err := f.reconcile(); err == nil || f.state().Issue.State != "closed" {
		t.Fatalf("lost close response = %v, state %s", err, f.state().Issue.State)
	}
	f.reopenStore()
	f.s.resync(context.Background())
	if !f.s.queued(7) {
		t.Fatal("resync lost the unfinished close claim")
	}
	f.must()
	m, err := f.s.store.Membership()
	if _, joined := m.Joined[7]; err != nil || joined {
		t.Fatalf("joined state after confirmed closure = %v, %v", m.Joined, err)
	}
	if f.writes("PATCH issues/7") != 1 || len(f.closings()) != 1 {
		t.Fatalf("closure repeated: %v", f.state().Writes)
	}
}

func TestIssueBlockedByParentWaits(t *testing.T) {
	f := newFixture(t, "kind/task")
	blocker := github.Issue{Number: 9, Title: "parent", State: "open", Type: typed(issue.TypeEpic), SubIssues: github.SubIssuesSummary{Total: 1}}
	f.edit(func(st *githubtest.State) { st.Blockers = []github.Issue{blocker} })

	act := f.next()
	if act.kind != actWait || !strings.Contains(act.reason, "#9") {
		t.Errorf("next = %v %q, want a wait on #9", act.kind, act.reason)
	}

	blocker.State = "closed"
	f.edit(func(st *githubtest.State) { st.Blockers = []github.Issue{blocker} })
	if act := f.next(); act.kind != actPlan {
		t.Errorf("next = %v %q after the parent closed, want a plan", act.kind, act.reason)
	}
}

func TestParentsBlockerHoldsSubIssue(t *testing.T) {
	f := newFixture(t, "kind/task")
	blocker := github.Issue{Number: 5, Title: "prerequisite", State: "open"}
	parent := github.Issue{Number: 9, Title: "parent", State: "open", Type: typed(issue.TypeEpic), SubIssues: github.SubIssuesSummary{Total: 1}}
	f.edit(func(st *githubtest.State) { st.Parent = 9 })
	f.other(parent, 0, blocker)

	act := f.next()
	if act.kind != actWait || !strings.Contains(act.reason, "#5") {
		t.Errorf("next = %v %q, want a wait on #5", act.kind, act.reason)
	}

	blocker.State = "closed"
	f.other(parent, 0, blocker)
	if act := f.next(); act.kind != actPlan {
		t.Errorf("next = %v %q after the blocker closed, want a plan", act.kind, act.reason)
	}
}

// A grandparent's blocker holds the issue too, and a parent that is closed
// holds nothing.
func TestAncestorsBlockersHoldSubIssueThroughEveryLevel(t *testing.T) {
	f := newFixture(t, "kind/task")
	open := func(n, total int) github.Issue {
		return github.Issue{Number: n, State: "open", Type: typed(issue.TypeEpic), SubIssues: github.SubIssuesSummary{Total: total}}
	}
	f.edit(func(st *githubtest.State) { st.Parent = 9 })
	f.other(open(9, 1), 10)
	f.other(open(10, 1), 0, open(5, 0))

	if act := f.next(); act.kind != actWait || !strings.Contains(act.reason, "#5") {
		t.Errorf("next = %v %q, want a wait on the grandparent's blocker #5", act.kind, act.reason)
	}
}

// followUp gives issue 7, which is not an epic, sub-issues of its own.
func (f *fixture) followUp(subs ...github.Issue) {
	f.edit(func(st *githubtest.State) {
		st.Issue.Type = typed("Task")
		st.SubIssues = map[int][]github.Issue{7: subs}
	})
}

// An issue that is not an epic, with its own Done-when, is planned and then
// implemented while its follow-up sub-issue is open, and its author is shown the
// sub-issue. An implementation that still waits on, or never briefs, the
// sub-issue fails here; one that only derives the plan step fails at the
// implementer attempt.
func TestIssueWithFollowUpSubIssueGetsImplementerAttempt(t *testing.T) {
	f, h := replanFixture(t, []string{planResult(t), replanDelivery})
	f.edit(func(st *githubtest.State) {
		st.Issue.Body = filingtest.FormBody("The queue expires leases.", "the queue expires leases.")
	})
	f.followUp(subIssue(8, "open", ""))

	f.replanStep(actPlan)
	f.replanStep(actImplement)

	if len(h.specs) != 2 {
		t.Fatalf("got %d model calls, want a planner and an implementer", len(h.specs))
	}
	briefHas(t, h.specs[1].Brief, []string{"the queue expires leases.", "## Linked work", "o/r#8 (issue, open; sub-issue)"}, nil)
	assertNotHeld(t, f)
	if st := f.state(); st.Issue.State != "open" {
		t.Errorf("issue is %s with labels %v, want it open and not Action needed", st.Issue.State, f.labels())
	}
}

// Closing the follow-up, whatever the reason, neither closes nor escalates the
// issue. An implementation that drops the wait but keeps deciding the issue
// from its sub-issues closes it or makes it Action needed.
func TestClosingFollowUpSubIssueLeavesIssueWorked(t *testing.T) {
	for _, reason := range []string{"completed", "not_planned", "duplicate"} {
		t.Run(reason, func(t *testing.T) {
			f := newFixture(t, "kind/task")
			f.followUp(subIssue(8, "closed", reason))

			if act := f.next(); act.kind != actPlan {
				t.Errorf("next = %v %q, want a plan", act.kind, act.reason)
			}
			f.must()

			if st := f.state(); st.Issue.State == "closed" || slices.Contains(st.Writes, "PATCH issues/7") {
				t.Errorf("the issue was closed: %q", st.Writes)
			}
			assertNotHeld(t, f)
			assertNoStatements(t, f)
		})
	}
}

// A spike's investigator is shown its sub-issues and their states, so its
// follow-ups leave their work to them.
func TestInvestigatorBriefListsSubIssues(t *testing.T) {
	f := newFiling(t, "kind/spike")
	f.followUp(subIssue(8, "open", ""), subIssue(9, "closed", "completed"))
	ctx := context.Background()
	f.repo.Fetch()
	if _, err := f.s.ws.Checkout(ctx, 7, "origin/main"); err != nil {
		t.Fatal(err)
	}
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}

	brief, _, err := f.s.briefs.InvestigateBrief(ctx, o.Snapshot, nil, "two/c/low")
	if err != nil {
		t.Fatal(err)
	}

	briefHas(t, brief, []string{"o/r#8 (issue, open; sub-issue)", "o/r#9 (issue, closed; sub-issue)"}, nil)
}

// The author's brief names each sub-issue and its state, open or closed.
func TestBriefListsSubIssues(t *testing.T) {
	f := newFixture(t, "kind/task")
	f.followUp(subIssue(8, "open", ""), subIssue(9, "closed", "completed"))
	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}

	brief, err := f.s.briefs.ImplementBrief(ctx, o.Snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}

	briefHas(t, brief, []string{"o/r#8 (issue, open; sub-issue)", "o/r#9 (issue, closed; sub-issue)"}, nil)
}

// Only an open epic's blockers hold an issue, found through any issue above it.
// An implementation that counts the intermediate issue waits on #5, and one
// that stops at it or at a closed one never reaches #6.
func TestOnlyEpicsBlockersHoldThroughNonEpicParents(t *testing.T) {
	for _, state := range []string{"open", "closed"} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t, "kind/task")
			epic := github.Issue{Number: 10, State: "open", Type: typed(issue.TypeEpic), SubIssues: github.SubIssuesSummary{Total: 1}}
			middle := github.Issue{Number: 9, State: state, Type: typed("Task"), SubIssues: github.SubIssuesSummary{Total: 1}}
			f.edit(func(st *githubtest.State) { st.Parent = 9 })
			f.other(middle, 10, github.Issue{Number: 5, State: "open"})
			f.other(epic, 0, github.Issue{Number: 6, State: "open"})

			act := f.next()

			if act.kind != actWait || !strings.Contains(act.reason, "#6") || strings.Contains(act.reason, "#5") {
				t.Errorf("next = %v %q, want a wait on #6 and not #5", act.kind, act.reason)
			}
		})
	}
}

// An epic discovered via its only selected child must remain selected after
// the child closes, even on the first poll following a restart.
func TestParentSelectionSurvivesLastSelectedChild(t *testing.T) {
	f := newFiling(t, "kindling")
	f.addEpic(20)
	f.edit(func(st *githubtest.State) {
		st.Issue.User.Login = "me"
		st.Parent = 20
		st.SubIssues = map[int][]github.Issue{20: {st.Issue}}
		st.ListGraph = true
	})
	ctx := context.Background()
	f.s.resync(ctx)
	if !f.s.selected[20] {
		t.Fatal("epic did not join via its child")
	}
	f.edit(func(st *githubtest.State) {
		st.Issue.State, st.Issue.StateReason = "closed", "duplicate"
		st.SubIssues[20] = []github.Issue{st.Issue}
	})
	f.reopenStore()
	f.s.resync(ctx)
	if !f.s.selected[20] {
		t.Fatal("epic disappeared with its last selected child")
	}
	if err := f.s.reconcile(ctx, 20); err != nil {
		t.Fatal(err)
	}
	if f.state().View(20).State != "closed" {
		t.Fatal("joined epic did not close")
	}
}

func TestOrdinaryIssueClosesWithOpenFollowUp(t *testing.T) {
	f := newFiling(t, "kind/task")
	mergedDesign(f, doneRow(config.RoleImplementer, withHead("h1")))
	f.followUp(subIssue(8, "open", ""))
	f.must()
	if f.state().Issue.State != "closed" {
		t.Fatal("merged ordinary issue waited for its open follow-up")
	}
}
