package control

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func stallIssue(n int, labels ...string) github.Issue {
	i := labelled(n, labels...)
	i.ID, i.State, i.User.Login = int64(n)*1000, "open", "me"
	return i
}

// findStalls runs the verdicts and the report as resync does.
func (s *Kindling) findStalls(chosen []github.Issue, local map[int]github.Issue, blockersOf map[int][]github.Issue,
	selected map[int]bool, openPR map[int]*github.PR, running map[int]bool,
) backlog.Stalls {
	verdicts := s.unworkedBlockers(chosen, local, blockersOf, selected, openPR, running)
	return backlog.FindStalls(chosen, blockersOf, selected, openPR, running, verdicts)
}

// Reject a direct-only report, actions aimed at transitive dependants, and
// classification that ignores admission or uses the selection label as the
// only way to recognise a design.
func TestStallsClassifiesDeadEnds(t *testing.T) {
	s := &Kindling{
		id: identity{authors: []string{"me"}},
		cfg: holding(&config.Config{Issues: config.Issues{
			Exclude: []string{"kindling/skip"}, Labels: []string{issue.LabelTask},
			DesignKind: "kind/design", DesignLabel: "kindling/design", SpikeLabel: "kind/spike",
		}}),
	}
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
			report := s.findStalls([]github.Issue{root, worked, otherRoot}, map[int]github.Issue{13: b, 25: worked, 30: root, 31: otherRoot},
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
	s := &Kindling{
		id:  identity{authors: []string{"me"}},
		cfg: holding(&config.Config{Issues: config.Issues{Exclude: []string{"kindling/skip"}}}),
	}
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

	blocked := s.findStalls(list, local, edges, selected, nil, running)
	if blocked.Ready {
		t.Error("a selected parent with no blockers hid the stall")
	}
	openPRs := map[int]*github.PR{25: githubtest.OpenPR("head", false)}
	progress := s.findStalls(list, local, edges, selected, openPRs, running)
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
	progress = s.findStalls(list, local, edges, selected, openPRs, running)
	if len(progress.DeadEnds) != 0 {
		t.Errorf("running selected issue exposed its own blockers: %+v", progress.DeadEnds)
	}
}

// Reject treating a blocker with a held PR as able to progress.
func TestResyncClassifiesBlockerHeldOnPullRequest(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.s.setSlots(0)
	f.add(labelled(13, issue.LabelTask))
	f.edit(func(st *githubtest.State) {
		pr := githubtest.OpenPR("head", false)
		pr.Head.Ref = issue.BranchName(13)
		pr.Labels = []github.Label{{Name: issue.LabelActionNeeded}}
		st.PR = pr
		st.Edges = map[int][]int{7: {13}}
	})

	f.s.resync(context.Background())
	ends := f.s.snapshot().DeadEnds
	if len(ends) != 1 || ends[0].Number != 13 || ends[0].Reason != "is Action needed" ||
		!slices.Equal(ends[0].Holds, []int{7}) || !f.s.statuses.stalls.Stalled(0) {
		t.Errorf("resync reported %+v, want a stall on #13 holding #7", f.s.statuses.stalls)
	}
}

// Reject scoping identity to the issue number or dropping external blockers.
func TestStallsReportsExternalBlockerWithLocalNumber(t *testing.T) {
	s := &Kindling{id: identity{authors: []string{"me"}}, cfg: holding(&config.Config{})}
	local := stallIssue(25)
	external := local
	external.ID = 999
	report := s.findStalls([]github.Issue{local}, map[int]github.Issue{25: local},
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

// Reject warning on every pass or suppressing a warning after its report
// changes or a new stall begins.
func TestRecordStallsLogsChanges(t *testing.T) {
	var log bytes.Buffer
	s := &Kindling{log: slog.New(slog.NewJSONHandler(&log, nil))}
	r := backlog.Stalls{
		Selected: 5,
		DeadEnds: []backlog.DeadEnd{{Number: 13, Holds: []int{25}, ID: 13000}},
		Cycles: []backlog.Cycle{{
			Members: []int{3, 5, 7}, Text: "#3 is blocked by #5; #5 is blocked by #7; #7 is blocked by #3",
			Key: "cycle:[3000 5000 7000]",
		}},
	}
	count := func(message string, want int) {
		t.Helper()
		got := 0
		for line := range strings.Lines(log.String()) {
			if strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, `"msg":"`+message+`"`) {
				got++
			}
		}
		if got != want {
			t.Errorf("%q warned %d times, want %d:\n%s", message, got, want, log.String())
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for range 3 {
		s.statuses.recordStalls(s.log, r, len(s.running))
	}
	count("dead end", 1)
	count("dependency cycle", 1)
	count("selection stalled", 1)

	r.DeadEnds = slices.Clone(r.DeadEnds)
	r.DeadEnds[0].Holds = []int{25, 30}
	s.statuses.recordStalls(s.log, r, len(s.running))
	r.Ready = true
	s.statuses.recordStalls(s.log, r, len(s.running))
	r.Ready = false
	s.statuses.recordStalls(s.log, r, len(s.running))
	count("dead end", 2)
	count("dependency cycle", 1)
	count("selection stalled", 2)
}

// Reject stopping selection at a design or marking its spike a dead end.
func TestResyncSelectsSpikeBehindDesign(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.s.setSlots(0)
	f.add(labelled(13, "kind/design"))
	f.add(labelled(14, "kind/spike"))
	f.add(labelled(15, "kind/spike"))
	f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{7: {13}, 13: {14}, 14: {15}} })

	f.s.resync(context.Background())
	if !f.s.poll.selected[14] || !f.s.poll.selected[15] || len(f.s.snapshot().DeadEnds) != 0 {
		t.Errorf("selection = %v, dead ends = %+v", f.s.poll.selected, f.s.snapshot().DeadEnds)
	}
}
