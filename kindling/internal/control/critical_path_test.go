package control

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func askCriticalPath(s *Kindling, number string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/critical-path/"+number, nil)
	r.SetPathValue("issue", number)
	w := httptest.NewRecorder()
	s.serveCriticalPath(w, r)
	return w
}

func readCriticalPath(t *testing.T, s *Kindling, number int) status.CriticalPath {
	t.Helper()
	w := askCriticalPath(s, strconv.Itoa(number))
	if w.Code != http.StatusOK {
		t.Fatalf("critical path for #%d: %d %s", number, w.Code, w.Body)
	}
	var result status.CriticalPath
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func requireCriticalPath(t *testing.T, s *Kindling, number int, want ...int) []status.IssueState {
	t.Helper()
	result := readCriticalPath(t, s, number)
	var got []int
	for _, row := range result.Path {
		got = append(got, row.Number)
	}
	if !slices.Equal(got, want) || len(result.Cycles) != 0 {
		t.Fatalf("path for #%d = %v, cycles %v, want path %v", number, got, result.Cycles, want)
	}
	return result.Path
}

// Reject ignoring open sub-issues, or applying an epic's blockers to the epic
// alone.
func TestCriticalPathThroughEpic(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.addEpic(20)
	for _, n := range []int{9, 11, 12, 13, 14} {
		f.add(labelled(n, issue.LabelTask))
	}
	f.edit(func(st *githubtest.State) {
		st.Edges = map[int][]int{20: {9}, 12: {13}, 13: {14}}
		st.Parents = map[int]int{11: 20, 12: 20}
		st.SubIssues = map[int][]github.Issue{20: {st.View(11), st.View(12)}}
	})
	f.s.resync(context.Background())
	requireCriticalPath(t, f.s, 20, 14, 13, 12, 20)

	f.edit(func(st *githubtest.State) { st.Update(12, func(i *github.Issue) { i.State = "closed" }) })
	f.s.resync(context.Background())
	requireCriticalPath(t, f.s, 20, 9, 11, 20)
}

// Keep reporting the last poll until resync, then exclude the closed blocker.
func TestCriticalPathDropsClosedBlockerOnResync(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.add(labelled(11, issue.LabelTask))
	f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{7: {11}} })
	f.s.resync(context.Background())
	requireCriticalPath(t, f.s, 7, 11, 7)

	f.edit(func(st *githubtest.State) { st.Update(11, func(i *github.Issue) { i.State = "closed" }) })
	requireCriticalPath(t, f.s, 7, 11, 7)
	f.s.resync(context.Background())
	requireCriticalPath(t, f.s, 7, 7)
}

// Reject overwriting the last complete graph when a parent read fails.
func TestCriticalPathKeepsLastCompleteGraph(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.add(labelled(11, issue.LabelTask))
	f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{7: {11}} })
	f.s.resync(context.Background())
	requireCriticalPath(t, f.s, 7, 11, 7)

	f.edit(func(st *githubtest.State) {
		st.Edges = nil
		st.Parent = 99
	})
	f.s.resync(context.Background())
	requireCriticalPath(t, f.s, 7, 11, 7)
}

// Reject following the listing order or sorting by database ID on a tie.
func TestCriticalPathTiesUseIssueNumber(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.add(github.Issue{Number: 11, ID: 15000})
	f.add(github.Issue{Number: 13, ID: 10000})
	f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{7: {13, 11}} })
	f.s.resync(context.Background())
	requireCriticalPath(t, f.s, 7, 11, 7)
}

// Reject dropping rows missing from status, overlooking a PR hold, or treating
// an unheld PR as a reason to hide why an issue was unselected.
func TestCriticalPathReportsIssueStatus(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.add(labelled(11))
	f.add(labelled(13, issue.LabelTask))
	f.edit(func(st *githubtest.State) {
		unselected := githubtest.OpenPR("unselected", false)
		unselected.Head.Ref = issue.BranchName(11)
		onHold := githubtest.OpenPR("held", false)
		onHold.Number = 71
		onHold.Head.Ref = issue.BranchName(13)
		onHold.Labels = []github.Label{{Name: issue.LabelActionNeeded}}
		st.PR, st.OtherPRs = unselected, []github.PR{*onHold}
		st.Edges = map[int][]int{7: {13}, 13: {11}}
	})
	f.s.resync(context.Background())
	rows := requireCriticalPath(t, f.s, 7, 11, 13, 7)
	if got := rows[0]; got.Action != "none" || got.Reason != "not worked: is not selected (it lacks `kind/task`)" {
		t.Errorf("unselected row = %+v", got)
	}
	if got := rows[1]; got.Action != "none" || got.Reason != "not worked: is Action needed" {
		t.Errorf("held row = %+v", got)
	}
	want := f.s.status[7]
	if got := rows[2]; want.Action != "wait" || got.Action != want.Action || got.Title != want.Title ||
		got.Reason != want.Reason || !got.Updated.Equal(want.Updated) {
		t.Errorf("listed row = %+v, want status %+v", got, want)
	}
}

// Reject using the local status for an external blocker with the same number.
func TestCriticalPathExternalBlocker(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.edit(func(st *githubtest.State) {
		st.ForeignBlockers = map[int][]github.Issue{7: {{
			Number: 7, ID: 9999, Title: "Foreign issue", State: "open", RepositoryURL: "https://api.github.com/repos/other/repo",
		}}}
	})
	f.s.resync(context.Background())
	rows := requireCriticalPath(t, f.s, 7, 7, 7)
	if got := rows[0]; got.Title != "" || got.Action != "none" || got.Reason != "not worked: is in another repository" {
		t.Errorf("external row = %+v", got)
	}
	if rows[1].Action != "wait" {
		t.Errorf("local row = %+v, want a recorded wait", rows[1])
	}
}

// Reject reusing the stall cycles, which have no edge from the epic to its
// sub-issue.
func TestCriticalPathCycleThroughEpic(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.addEpic(20)
	f.add(labelled(11, issue.LabelTask))
	f.add(labelled(13, issue.LabelTask))
	f.edit(func(st *githubtest.State) {
		st.Edges = map[int][]int{11: {13}, 13: {20}}
		st.Parents = map[int]int{11: 20}
		st.SubIssues = map[int][]github.Issue{20: {st.View(11)}}
	})
	f.s.resync(context.Background())
	result := readCriticalPath(t, f.s, 20)
	if len(result.Path) != 0 || len(result.Cycles) != 1 {
		t.Fatalf("got %+v, want one cycle and no path", result)
	}
	cycle := result.Cycles[0]
	if !slices.Equal(cycle.Members, []int{11, 13, 20}) || cycle.Text != "#11 waits for #13; #13 waits for #20; #20 waits for #11" {
		t.Errorf("cycle = %+v", cycle)
	}

	// A sub-issue can inherit a blocker that is itself.
	f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{20: {11}} })
	f.s.resync(context.Background())
	result = readCriticalPath(t, f.s, 20)
	if len(result.Path) != 0 || len(result.Cycles) != 1 || result.Cycles[0].Text != "#11 waits for #11" {
		t.Errorf("got %+v, want a self-cycle on #11", result)
	}
}

// Distinguish invalid input, an unpublished graph, and issues that were absent
// from the listing for different reasons.
func TestCriticalPathTargetDiagnostics(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	row := askCriticalPath(f.s, "7")
	if row.Code != http.StatusServiceUnavailable {
		t.Fatalf("before resync: %d %s", row.Code, row.Body)
	}
	f.add(github.Issue{Number: 11, State: "closed"})
	f.add(github.Issue{Number: 12, State: "closed", PullRequest: &github.IssuePR{}})
	f.add(labelled(13, issue.LabelTask))
	f.add(labelled(14, issue.LabelTask))
	f.edit(func(st *githubtest.State) {
		st.Unlisted = map[int]bool{13: true, 14: true}
		st.FailOn = "GET issues/14"
	})
	f.s.resync(context.Background())
	path := requireCriticalPath(t, f.s, 7, 7)
	if path[0].Reason != "not looked at yet" {
		t.Errorf("unreconciled row = %+v", path[0])
	}
	for _, tc := range []struct {
		issue string
		code  int
		want  string
	}{
		{"zero", http.StatusBadRequest, "issue number must be a positive integer"},
		{"0", http.StatusBadRequest, "issue number must be a positive integer"},
		{"99", http.StatusNotFound, "#99 does not exist in o/r"},
		{"11", http.StatusConflict, "#11 is closed"},
		{"12", http.StatusConflict, "#12 is a pull request"},
		{"13", http.StatusConflict, "#13 is newer than the last poll. Run kindling resync"},
		{"14", http.StatusBadGateway, "HTTP 500"},
	} {
		w := askCriticalPath(f.s, tc.issue)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.want) ||
			!strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
			t.Errorf("issue %s: %d %s (%s), want %d %q in plain text",
				tc.issue, w.Code, w.Body, w.Header().Get("Content-Type"), tc.code, tc.want)
		}
	}
}
