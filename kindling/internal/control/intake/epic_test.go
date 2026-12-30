package intake

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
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
		if got := githubtest.LabelNames(f.issue(n)); !slices.Equal(got, want) {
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
	f.log(&logged)
	f.add(github.Issue{Number: 21, Labels: labelsNamed(issue.LabelEpic, "kind/task")})
	f.edit(func(st *githubtest.State) { st.DropType = true })

	f.keepEpics(nil)

	if got := githubtest.LabelNames(f.issue(21)); !slices.Equal(got, []string{issue.LabelEpic, "kind/task"}) {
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
		f.edit(func(st *githubtest.State) {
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

	reports := f.keepEpics(map[int]bool{30: true})

	want := []Report{
		{30, problemEpicPR},
		{31, problemClosedEpic},
		{34, problemNoDoneWhen},
	}
	if !slices.Equal(reports, want) {
		t.Errorf("reports = %v, want %v", reports, want)
	}
	if w := f.state().Writes; len(w) != 0 {
		t.Errorf("writes %q", w)
	}
}
