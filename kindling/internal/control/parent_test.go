package control

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func subIssue(n int, state, reason string) github.Issue {
	return github.Issue{ID: int64(n), Number: n, Title: fmt.Sprintf("part %d", n), State: state, StateReason: reason}
}

// subIssues makes issue 7 an epic with the given sub-issues.
func (f *fixture) subIssues(subs ...github.Issue) {
	f.edit(func(st *ghState) {
		st.Issue.Type = typed(typeEpic)
		st.SubIssues = map[int][]github.Issue{7: subs}
	})
}

func (f *fixture) other(i github.Issue, parent int, blockers ...github.Issue) {
	f.edit(func(st *ghState) {
		if st.Others == nil {
			st.Others = map[int]otherIssue{}
		}
		st.Others[i.Number] = otherIssue{Issue: i, Parent: parent, Blockers: blockers}
	})
}

// closingComment posts a closing marker on issue n as author.
func (f *fixture) closingComment(n int, author string, moved ...int) {
	f.t.Helper()
	marker, err := encodeMarker(kindClosing, Closing{Moved: moved})
	if err != nil {
		f.t.Fatal(err)
	}
	f.edit(func(st *ghState) { st.comment(n, author, "Its requirements moved.\n\n"+marker) })
}

func (f *fixture) closings() []string {
	var found []string
	for _, c := range f.state().Comments[7] {
		if strings.Contains(c.Body, markerPrefix(kindClosing)) {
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
	f.edit(func(st *ghState) { st.FailAt = 2 })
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

func TestDroppedSubIssueMakesParentActionNeeded(t *testing.T) {
	for _, reason := range []string{"not_planned", "duplicate"} {
		t.Run(reason, func(t *testing.T) {
			f := newFixture(t, "kind/task")
			f.subIssues(subIssue(8, "closed", "completed"), subIssue(9, "closed", reason))

			f.must()

			st := f.state()
			if !slices.Contains(f.labels(), labelActionNeeded) {
				t.Errorf("labels = %v, want %s", f.labels(), labelActionNeeded)
			}
			if s := f.statements(); len(s) != 1 || !strings.Contains(s[0], "#9") || strings.Contains(s[0], "#8") {
				t.Errorf("statements = %q, want one naming #9 only", s)
			}
			if slices.Contains(st.Writes, "PATCH issues/7") || st.Issue.State == "closed" {
				t.Errorf("a parent with a dropped sub-issue was closed: %q", st.Writes)
			}
		})
	}
}

func TestAccountedSubIssueCountsAsCompleted(t *testing.T) {
	f := newFixture(t, "kind/task")
	f.s.self = "kindling-bot"
	f.s.authors = admittedAuthors(f.s.self, f.s.trusted)
	f.subIssues(subIssue(8, "closed", "completed"), subIssue(9, "closed", "not_planned"))
	f.closingComment(9, "a", 12)
	f.other(subIssue(12, "open", ""), 0)

	act := f.next()
	if act.kind != actWait || !strings.Contains(act.reason, "#12") {
		t.Fatalf("next = %v %q, want a wait for #12", act.kind, act.reason)
	}
	f.must()
	if f.state().Issue.State == "closed" {
		t.Fatal("closed before the issue its requirements moved to")
	}

	f.other(subIssue(12, "closed", "completed"), 0)
	f.must()
	if f.state().Issue.State != "closed" {
		t.Errorf("not closed once #12 closed; next = %v", f.next().kind)
	}
}

// Using the admission rule for closing would accept kindling's implicit login.
func TestClosingMarkerRequiresTrustedLogin(t *testing.T) {
	for _, tc := range []struct {
		name, login string
		listSelf    bool
		want        bool
	}{
		{"first trusted login", "a", false, true},
		{"second trusted login", "b", false, true},
		{"implicit kindling login", "kindling-bot", false, false},
		{"outsider", "other", false, false},
		{"listed kindling login", "kindling-bot", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "kind/task")
			f.s.self = "kindling-bot"
			if tc.listSelf {
				f.s.trusted = append(f.s.trusted, f.s.self)
			}
			f.s.authors = admittedAuthors(f.s.self, f.s.trusted)
			f.subIssues(subIssue(9, "closed", "not_planned"))
			f.closingComment(9, tc.login, 12)
			f.other(subIssue(12, "closed", "completed"), 0)

			f.must()

			if closed := f.state().Issue.State == "closed"; closed != tc.want {
				t.Errorf("parent closed = %t with a closing marker by %s, want %t", closed, tc.login, tc.want)
			}
			if held := slices.Contains(f.labels(), labelActionNeeded); held == tc.want {
				t.Errorf("parent held = %t with a closing marker by %s, want %t", held, tc.login, !tc.want)
			}
		})
	}
}

func TestIssueBlockedByParentWaits(t *testing.T) {
	f := newFixture(t, "kind/task")
	blocker := github.Issue{Number: 9, Title: "parent", State: "open", Type: typed(typeEpic), SubIssues: github.SubIssuesSummary{Total: 1}}
	f.edit(func(st *ghState) { st.Blockers = []github.Issue{blocker} })

	act := f.next()
	if act.kind != actWait || !strings.Contains(act.reason, "#9") {
		t.Errorf("next = %v %q, want a wait on #9", act.kind, act.reason)
	}

	blocker.State = "closed"
	f.edit(func(st *ghState) { st.Blockers = []github.Issue{blocker} })
	if act := f.next(); act.kind != actPlan {
		t.Errorf("next = %v %q after the parent closed, want a plan", act.kind, act.reason)
	}
}

func TestParentsBlockerHoldsSubIssue(t *testing.T) {
	f := newFixture(t, "kind/task")
	blocker := github.Issue{Number: 5, Title: "prerequisite", State: "open"}
	parent := github.Issue{Number: 9, Title: "parent", State: "open", Type: typed(typeEpic), SubIssues: github.SubIssuesSummary{Total: 1}}
	f.edit(func(st *ghState) { st.Parent = 9 })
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
		return github.Issue{Number: n, State: "open", Type: typed(typeEpic), SubIssues: github.SubIssuesSummary{Total: total}}
	}
	f.edit(func(st *ghState) { st.Parent = 9 })
	f.other(open(9, 1), 10)
	f.other(open(10, 1), 0, open(5, 0))

	if act := f.next(); act.kind != actWait || !strings.Contains(act.reason, "#5") {
		t.Errorf("next = %v %q, want a wait on the grandparent's blocker #5", act.kind, act.reason)
	}
}

// followUp gives issue 7, which is not an epic, sub-issues of its own.
func (f *fixture) followUp(subs ...github.Issue) {
	f.edit(func(st *ghState) {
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
	f.edit(func(st *ghState) {
		st.Issue.Body = formBody("The queue expires leases.", "the queue expires leases.")
	})
	f.followUp(subIssue(8, "open", ""))

	f.replanStep(actPlan)
	f.replanStep(actImplement)

	if len(h.specs) != 2 {
		t.Fatalf("got %d model calls, want a planner and an implementer", len(h.specs))
	}
	briefHas(t, h.specs[1].Brief, []string{"the queue expires leases.", "## Linked work", "o/r#8 (issue, open; sub-issue)"}, nil)
	if st := f.state(); st.Issue.State != "open" || slices.Contains(f.labels(), labelActionNeeded) {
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
			if slices.Contains(f.labels(), labelActionNeeded) || len(f.statements()) != 0 {
				t.Errorf("the issue was escalated: labels %v, statements %q", f.labels(), f.statements())
			}
		})
	}
}

// A spike's investigator is shown its sub-issues and their states, so its
// follow-ups leave their work to them.
func TestInvestigatorBriefListsSubIssues(t *testing.T) {
	f := newFiling(t, "kind/spike")
	f.followUp(subIssue(8, "open", ""), subIssue(9, "closed", "completed"))
	ctx := context.Background()
	f.repo.fetch()
	if _, err := f.s.ws.checkout(ctx, 7, "origin/main"); err != nil {
		t.Fatal(err)
	}
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}

	brief, _, err := f.s.investigateBrief(ctx, o, nil, "two/c/low")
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

	brief, err := f.s.implementBrief(ctx, o, nil)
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
			epic := github.Issue{Number: 10, State: "open", Type: typed(typeEpic), SubIssues: github.SubIssuesSummary{Total: 1}}
			middle := github.Issue{Number: 9, State: state, Type: typed("Task"), SubIssues: github.SubIssuesSummary{Total: 1}}
			f.edit(func(st *ghState) { st.Parent = 9 })
			f.other(middle, 10, github.Issue{Number: 5, State: "open"})
			f.other(epic, 0, github.Issue{Number: 6, State: "open"})

			act := f.next()

			if act.kind != actWait || !strings.Contains(act.reason, "#6") || strings.Contains(act.reason, "#5") {
				t.Errorf("next = %v %q, want a wait on #6 and not #5", act.kind, act.reason)
			}
		})
	}
}
