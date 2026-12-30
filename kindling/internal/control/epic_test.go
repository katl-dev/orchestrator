package control

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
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
	i, ok := f.state().find(n)
	if !ok {
		f.t.Fatalf("no issue #%d", n)
	}
	return i
}

func labelNames(i github.Issue) []string {
	var names []string
	for _, l := range i.Labels {
		names = append(names, l.Name)
	}
	slices.Sort(names)
	return names
}

// An epic is never worked, with or without sub-issues and whatever it carries.
// An implementation that recognises an epic only by its sub-issues, or by the
// label, or that reads no type from GraphQL, starts an attempt on it.
func TestEpicIsNeverWorked(t *testing.T) {
	f := newFixture(t, "kind/task")
	f.edit(func(st *ghState) { st.Issue.Type = typed(issue.TypeEpic) })

	act := f.next()
	f.must()

	if act.kind != actNone {
		t.Errorf("next = %v (%s), want none", act.kind, act.reason)
	}
	if w := f.state().Writes; len(w) != 0 {
		t.Errorf("writes %q", w)
	}

	t.Run("a task labelled as an epic is worked", func(t *testing.T) {
		f := newFixture(t, "kind/task", issue.LabelEpic)
		f.edit(func(st *ghState) { st.Issue.Type = typed("Task") })

		if act := f.next(); act.kind == actNone {
			t.Errorf("next = none (%s), want work", act.reason)
		}
	})
}

// The type decides. An implementation that writes unconditionally, lets the
// label retype an issue of another type, strips labels that are not kind/, or
// touches an outsider's issue fails here.
func TestEpicLabelFollowsType(t *testing.T) {
	f := newFixture(t)
	f.add(github.Issue{Number: 20, Type: typed(issue.TypeEpic), Labels: labelsNamed("kind/task", "area/x")})
	f.add(github.Issue{Number: 21, Labels: labelsNamed(issue.LabelEpic, "kind/task")})
	f.add(github.Issue{Number: 22, Type: typed("Task"), Labels: labelsNamed(issue.LabelEpic)})
	f.add(github.Issue{Number: 23, Type: typed(issue.TypeEpic), Labels: labelsNamed(issue.LabelEpic)})
	f.add(github.Issue{Number: 24, Type: typed(issue.TypeEpic), User: github.User{Login: "other"}, Labels: labelsNamed("kind/task")})

	f.keepEpics(nil)

	for n, want := range map[int][]string{
		20: {"area/x", issue.LabelEpic},
		21: {issue.LabelEpic},
		22: nil,
		23: {issue.LabelEpic},
		24: {"kind/task"},
	} {
		if got := labelNames(f.issue(n)); !slices.Equal(got, want) {
			t.Errorf("#%d labels = %v, want %v", n, got, want)
		}
	}
	if got := f.issue(21).Type; got == nil || got.Name != issue.TypeEpic {
		t.Errorf("#21 type = %v, want Epic", got)
	}
	if got := f.issue(22).Type; got == nil || got.Name != "Task" {
		t.Errorf("#22 type = %v, want Task", got)
	}
	if got := f.issue(24); got.Type.Name != issue.TypeEpic || len(got.Labels) != 1 {
		t.Errorf("#24 changed: %+v", got)
	}

	writes := len(f.state().Writes)
	f.keepEpics(nil)
	if after := f.state().Writes; len(after) != writes {
		t.Errorf("a second pass wrote %q", after[writes:])
	}
}

// GitHub drops a type it will not set without an error. An implementation that
// trusts the accepted write goes on to label an issue that has no type.
func TestEpicTypeNotSetIsAnError(t *testing.T) {
	f := newFixture(t)
	var logged bytes.Buffer
	f.logs.capture(&logged, slog.LevelInfo)
	f.add(github.Issue{Number: 21, Labels: labelsNamed(issue.LabelEpic, "kind/task")})
	f.edit(func(st *ghState) { st.DropType = true })

	f.keepEpics(nil)

	if got := labelNames(f.issue(21)); !slices.Equal(got, []string{issue.LabelEpic, "kind/task"}) {
		t.Errorf("#21 labels = %v, want unchanged", got)
	}
	for _, w := range f.state().Writes {
		if strings.Contains(w, "labels") {
			t.Errorf("write %q after the type was not set", w)
		}
	}
	if out := logged.String(); !strings.Contains(out, "push access") || !strings.Contains(out, "#21") {
		t.Errorf("log %q does not name the access", out)
	}
}

// Every reported case appears and nothing is repaired. An implementation that
// misses a case, reports a healthy epic with children, or closes, unlinks, retypes or labels a reported issue fails here.
func TestEpicReportsChangeNothing(t *testing.T) {
	f := newFixture(t)
	epic := func(n int, body string, subs ...github.Issue) {
		f.add(github.Issue{Number: n, Title: fmt.Sprintf("epic %d", n), Body: body, Type: typed(issue.TypeEpic), Labels: labelsNamed(issue.LabelEpic), SubIssues: github.SubIssuesSummary{Total: len(subs)}})
		f.edit(func(st *ghState) {
			if st.SubIssues == nil {
				st.SubIssues = map[int][]github.Issue{}
			}
			st.SubIssues[n] = subs
		})
	}
	child := func(n int) github.Issue {
		return github.Issue{Number: n, State: "open", Body: "Do it."}
	}

	epic(30, withDoneWhen)            // an open pull request
	epic(34, "Group of work.")        // no Done-when
	epic(35, withDoneWhen, child(36)) // healthy with an ordinary child
	epic(37, withDoneWhen, child(38)) // healthy
	f.add(github.Issue{Number: 31, Title: "closed", Body: withDoneWhen, State: "closed", Type: typed(issue.TypeEpic)})
	f.other(github.Issue{Number: 32, State: "open", User: github.User{Login: "me"}}, 31)
	f.add(github.Issue{Number: 33, Type: typed("Task"), SubIssues: github.SubIssuesSummary{Total: 1}}) // not an epic: no report
	f.add(child(36))
	f.add(child(38))

	f.keepEpics(map[int]bool{30: true})

	want := []Report{
		{30, problemEpicPR},
		{31, problemClosedEpic},
		{34, problemNoDoneWhen},
	}
	if got := f.s.snapshot().Reports; !slices.Equal(got, want) {
		t.Errorf("reports = %v, want %v", got, want)
	}
	if w := f.state().Writes; len(w) != 0 {
		t.Errorf("writes %q", w)
	}
}

// An issue groups under its nearest epic ancestor, and an epic with no issues
// still appears. An implementation that groups by the direct parent leaves #56
// under no epic, one that stops at a closed parent misses #59, and one that
// lists only epics with issues drops #60.
func TestStatusGroupsByEpic(t *testing.T) {
	f := newFixture(t)
	f.edit(func(st *ghState) { st.ListIssues = true })
	f.add(github.Issue{Number: 50, Title: "epic", Body: withDoneWhen, Type: typed(issue.TypeEpic), Labels: labelsNamed(issue.LabelEpic), SubIssues: github.SubIssuesSummary{Total: 2}})
	f.other(github.Issue{Number: 55, State: "open", User: github.User{Login: "me"}, SubIssues: github.SubIssuesSummary{Total: 1}}, 50)
	f.other(github.Issue{Number: 56, State: "open", User: github.User{Login: "me"}}, 55)
	f.add(github.Issue{Number: 57})
	f.other(github.Issue{Number: 58, State: "closed", User: github.User{Login: "me"}, SubIssues: github.SubIssuesSummary{Total: 1}}, 50)
	f.other(github.Issue{Number: 59, State: "open", User: github.User{Login: "me"}}, 58)
	f.add(github.Issue{Number: 60, Title: "empty", Body: withDoneWhen, Type: typed(issue.TypeEpic), Labels: labelsNamed(issue.LabelEpic)})
	f.s.status[56] = IssueState{Number: 56}
	f.s.status[57] = IssueState{Number: 57}
	f.s.status[59] = IssueState{Number: 59}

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
	want := []EpicState{
		{Number: 50, Title: "epic", Children: 2},
		{Number: 60, Title: "empty", Empty: true},
	}
	if !slices.Equal(st.Epics, want) {
		t.Errorf("epics = %v, want %v", st.Epics, want)
	}
}
