package selection

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// rules admits the login "me".
func rules(issues config.Issues) Rules {
	cfg := &config.Config{Issues: issues}
	return Rules{
		Config: func() *config.Config { return cfg },
		Trusts: func(login string) bool { return login == "me" },
	}
}

func typed(name string) *github.IssueType { return &github.IssueType{Name: name} }

// Listing a login twice, including kindling's own, must admit it only once.
func TestAdmittedAuthors(t *testing.T) {
	for _, tc := range []struct {
		name          string
		trusted, want []string
	}{
		{"distinct", []string{"a", "b"}, []string{"kindling-bot", "a", "b"}},
		{"duplicates", []string{"a", "b", "a", "kindling-bot"}, []string{"kindling-bot", "a", "b"}},
		{"shared login", []string{"kindling-bot"}, []string{"kindling-bot"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Authors("kindling-bot", tc.trusted)
			if !slices.Equal(got, tc.want) {
				t.Errorf("admitted authors = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSelects(t *testing.T) {
	s := rules(config.Issues{Exclude: []string{"kindling/skip"}})
	ghIssue := func(author string, labels ...string) github.Issue {
		i := github.Issue{User: github.User{Login: author}}
		for _, l := range labels {
			i.Labels = append(i.Labels, github.Label{Name: l})
		}
		return i
	}
	tests := []struct {
		name  string
		issue github.Issue
		want  bool
	}{
		{"allowed author", ghIssue("me", "kind/task"), true},
		{"other author", ghIssue("someone", "kind/task"), false},
		{"excluded label", ghIssue("me", "kind/task", "kindling/skip"), false},
	}
	for _, tt := range tests {
		if got := s.Selects(tt.issue); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

// A selected issue blocked by a parent waits on the parent's open sub-issues
// that kindling will never work, and the reason names them so that the
// maintainer sees what the wait depends on. A sub-issue that is selected is
// not named, since kindling will work it.
func TestBlockedReasonNamesSubIssuesKindlingWillNotWork(t *testing.T) {
	sub := func(n int, labels ...string) github.Issue {
		i := github.Issue{Number: n, Title: fmt.Sprintf("part %d", n), State: "open", User: github.User{Login: "me"}}
		for _, l := range labels {
			i.Labels = append(i.Labels, github.Label{Name: l})
		}
		return i
	}
	parent := github.Issue{Number: 9, Title: "parent", State: "open", Type: typed(issue.TypeEpic), SubIssues: github.SubIssuesSummary{Total: 3}}
	nested := sub(12, "kind/task")
	nested.Type, nested.SubIssues.Total = typed(issue.TypeEpic), 1

	unworked := UnworkedSubIssues(context.Background(), nil, nil, []github.Issue{parent}, map[int][]github.Issue{
		9: {sub(10), sub(11, "kind/task"), nested},
	}, map[int]bool{11: true})
	reason := backlog.BlockedReason(github.Issue{Number: 7}, []github.Issue{parent}, unworked, nil)

	if !strings.Contains(reason, "#9") || !strings.Contains(reason, "#10 (part 10)") {
		t.Errorf("reason = %q, want the parent #9 and the unlabelled sub-issue #10", reason)
	}
	if strings.Contains(reason, "#11") || strings.Contains(reason, "#12") {
		t.Errorf("reason = %q names a sub-issue kindling works or that is a parent", reason)
	}
}

func stallIssue(n int, labels ...string) github.Issue {
	i := github.Issue{Number: n}
	for _, l := range labels {
		i.Labels = append(i.Labels, github.Label{Name: l})
	}
	i.ID, i.State, i.User.Login = int64(n)*1000, "open", "me"
	return i
}

// findStalls runs the verdicts and the report as resync does.
func findStalls(r Rules, chosen []github.Issue, local map[int]github.Issue, blockersOf map[int][]github.Issue,
	selected map[int]bool, openPR map[int]*github.PR, running map[int]bool,
) backlog.Stalls {
	verdicts := r.UnworkedBlockers(chosen, local, blockersOf, selected, openPR, running)
	return backlog.FindStalls(chosen, blockersOf, selected, openPR, running, verdicts)
}

// Reject a direct-only report, actions aimed at transitive dependants, and
// classification that ignores admission or uses the selection label as the
// only way to recognise a design.
func TestStallsClassifiesDeadEnds(t *testing.T) {
	s := rules(config.Issues{
		Exclude:     []string{"kindling/skip"},
		Labels:      []string{issue.LabelTask},
		DesignKind:  "kind/design",
		DesignLabel: "kindling/design",
		SpikeLabel:  "kind/spike",
	})
	root, worked := stallIssue(30, issue.LabelTask), stallIssue(25, issue.LabelTask)
	otherRoot := stallIssue(31, issue.LabelTask)
	for _, tc := range []struct {
		name, author, label string
		reason, action      string
	}{
		{"excluded", "me", "kindling/skip", "carries `kindling/skip`", "remove `kindling/skip` from #13"},
		{"unadmitted", "stranger", issue.LabelTask, "was opened by @stranger, whose login is outside the admitted set (kindling and `github.trusted`)", "do #13 by hand"},
		{"held", "me", issue.LabelActionNeeded, "is Action needed", "resolve the hold on #13"},
		{"design", "me", "kind/design", "is a design issue without `kindling/design`", "add `kindling/design` to #13"},
		{"unselected", "me", "other", "is not selected (it lacks `kind/task`)", "remove the blocked-by link to #13 from #25"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := stallIssue(13, tc.label)
			b.User.Login = tc.author
			report := findStalls(s, []github.Issue{root, worked, otherRoot}, map[int]github.Issue{13: b, 25: worked, 30: root, 31: otherRoot},
				map[int][]github.Issue{30: {worked}, 31: {worked}, 25: {b}}, map[int]bool{25: true, 30: true, 31: true}, nil, nil)

			if len(report.DeadEnds) != 1 {
				t.Fatalf("dead ends = %+v, want one", report.DeadEnds)
			}
			d := report.DeadEnds[0]
			if d.Number != 13 || d.Reason != tc.reason || d.Action != tc.action || !slices.Equal(d.Holds, []int{25, 30, 31}) {
				t.Errorf("dead end = %+v, want #13 holding #25, #30 and #31, reason %q, action %q", d, tc.reason, tc.action)
			}
		})
	}
}

// Reject following blockers behind in-flight work, classifying an excluding
// label ahead of a running job, or treating an idle parent as ready.
func TestStallsStopsAtInFlightBlockers(t *testing.T) {
	s := rules(config.Issues{Exclude: []string{"kindling/skip"}})
	root, prIssue, jobIssue := stallIssue(30, issue.LabelTask), stallIssue(25, issue.LabelTask), stallIssue(20, "kindling/skip")
	b := stallIssue(13, "kindling/skip")
	parent := stallIssue(15)
	parent.Type = typed(issue.TypeEpic)
	parent.SubIssues.Total = 1
	list := []github.Issue{root, prIssue, jobIssue, parent}
	local := map[int]github.Issue{13: b, 15: parent, 20: jobIssue, 25: prIssue, 30: root}
	edges := map[int][]github.Issue{30: {prIssue, jobIssue}, 25: {b}, 20: {b}}
	selected := map[int]bool{30: true, 25: true, 15: true}
	running := map[int]bool{20: true}

	blocked := findStalls(s, list, local, edges, selected, nil, running)
	if blocked.Ready {
		t.Error("a selected parent with no blockers hid the stall")
	}
	openPRs := map[int]*github.PR{25: githubtest.OpenPR("head", false)}
	progress := findStalls(s, list, local, edges, selected, openPRs, running)
	if !progress.Ready || len(progress.DeadEnds) != 0 || len(progress.Cycles) != 0 {
		t.Errorf("in-flight work should make the selection ready with no reported blockage, got %+v", progress)
	}
	for _, b := range []github.Issue{prIssue, jobIssue} {
		if reason := progress.Reasons[b.ID]; reason != "" {
			t.Errorf("in-flight issue #%d classified as %q", b.Number, reason)
		}
	}

	// The same boundary applies when the running issue is itself a root.
	jobIssue.Labels = []github.Label{{Name: issue.LabelTask}}
	list[2], local[20], edges[30][1] = jobIssue, jobIssue, jobIssue
	selected[20] = true
	progress = findStalls(s, list, local, edges, selected, openPRs, running)
	if len(progress.DeadEnds) != 0 {
		t.Errorf("running selected issue exposed its own blockers: %+v", progress.DeadEnds)
	}
}

// Reject scoping identity to the issue number or dropping external blockers.
func TestStallsReportsExternalBlockerWithLocalNumber(t *testing.T) {
	s := rules(config.Issues{})
	local := stallIssue(25)
	external := local
	external.ID = 999
	report := findStalls(s, []github.Issue{local}, map[int]github.Issue{25: local},
		map[int][]github.Issue{25: {external}}, map[int]bool{25: true}, nil, nil)

	if len(report.Cycles) != 0 || len(report.DeadEnds) != 1 {
		t.Fatalf("cycles = %+v, dead ends = %+v, want one dead end and no cycle", report.Cycles, report.DeadEnds)
	}
	got := report.DeadEnds[0]
	if got.Number != 25 || got.Reason != "is in another repository" ||
		got.Action != "remove the blocked-by link to #25 from #25" || !slices.Equal(got.Holds, []int{25}) {
		t.Errorf("external dead end = %+v", got)
	}
}
