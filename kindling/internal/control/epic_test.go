package control

import (
	"context"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/intake"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func typed(name string) *github.IssueType { return &github.IssueType{Name: name} }

func labelsNamed(names ...string) []github.Label {
	var ls []github.Label
	for _, n := range names {
		ls = append(ls, github.Label{Name: n})
	}
	return ls
}

const withDoneWhen = "Group of work.\n\n" + issue.DoneWhenHeading + " the lease parser rejects a truncated entry."

func (f *fixture) keepEpics(withPR map[int]bool) {
	f.t.Helper()
	if err := f.s.keepEpics(context.Background(), withPR); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) issue(n int) github.Issue {
	f.t.Helper()
	i, ok := f.state().Find(n)
	if !ok {
		f.t.Fatalf("no issue #%d", n)
	}
	return i
}

// An epic is never worked, with or without sub-issues and whatever it carries.
// An implementation that recognises an epic only by its sub-issues, or by the
// label, or that reads no type from GraphQL, starts an attempt on it.
func TestEpicIsNeverWorked(t *testing.T) {
	f := newFixture(t, "kind/task")
	f.edit(func(st *githubtest.State) { st.Issue.Type = typed(issue.TypeEpic) })

	act := f.next()
	f.must()

	if act.Kind != decide.ActNone {
		t.Errorf("next = %v (%s), want none", act.Kind, act.Reason)
	}
	if w := f.state().Writes; len(w) != 0 {
		t.Errorf("writes %q", w)
	}

	t.Run("a task labelled as an epic is worked", func(t *testing.T) {
		f := newFixture(t, "kind/task", issue.LabelEpic)
		f.edit(func(st *githubtest.State) { st.Issue.Type = typed("Task") })

		if act := f.next(); act.Kind == decide.ActNone {
			t.Errorf("next = none (%s), want work", act.Reason)
		}
	})
}

// An issue groups under its nearest epic ancestor, and an epic with no issues
// still appears. An implementation that groups by the direct parent leaves #56
// under no epic, one that stops at a closed parent misses #59, and one that
// lists only epics with issues drops #60.
func TestStatusGroupsByEpic(t *testing.T) {
	f := newFixture(t)
	f.edit(func(st *githubtest.State) { st.ListIssues = true })
	f.add(github.Issue{Number: 50, Title: "epic", Body: withDoneWhen, Type: typed(issue.TypeEpic), Labels: labelsNamed(issue.LabelEpic), SubIssues: github.SubIssuesSummary{Total: 2}})
	f.other(github.Issue{Number: 55, State: "open", User: github.User{Login: "me"}, SubIssues: github.SubIssuesSummary{Total: 1}}, 50)
	f.other(github.Issue{Number: 56, State: "open", User: github.User{Login: "me"}}, 55)
	f.add(github.Issue{Number: 57})
	f.other(github.Issue{Number: 58, State: "closed", User: github.User{Login: "me"}, SubIssues: github.SubIssuesSummary{Total: 1}}, 50)
	f.other(github.Issue{Number: 59, State: "open", User: github.User{Login: "me"}}, 58)
	f.add(github.Issue{Number: 60, Title: "empty", Body: "Group of work.", Type: typed(issue.TypeEpic), Labels: labelsNamed(issue.LabelEpic)})
	f.s.statuses.issues[56] = status.IssueState{Number: 56}
	f.s.statuses.issues[57] = status.IssueState{Number: 57}
	f.s.statuses.issues[59] = status.IssueState{Number: 59}

	f.s.resync(context.Background())

	st := f.s.snapshot()
	epicOf := map[int]int{}
	for _, is := range st.Issues {
		epicOf[is.Number] = is.Epic
	}
	if epicOf[56] != 50 || epicOf[57] != 0 {
		t.Errorf("epics of #56 and #57 = %d and %d, want 50 and 0", epicOf[56], epicOf[57])
	}
	if epicOf[59] != 50 {
		t.Errorf("epic of #59 = %d, want 50", epicOf[59])
	}
	want := []intake.EpicState{
		{Number: 50, Title: "epic", Children: 2},
		{Number: 60, Title: "empty", Empty: true},
	}
	if !slices.Equal(st.Epics, want) {
		t.Errorf("epics = %v, want %v", st.Epics, want)
	}
	if len(st.Reports) != 1 || st.Reports[0].Issue != 60 {
		t.Errorf("reports = %v, want one on #60", st.Reports)
	}
}
