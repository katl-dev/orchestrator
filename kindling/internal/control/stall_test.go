package control

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type dependencyFixture struct {
	t          *testing.T
	nodes      map[int]github.Issue
	links      map[int][]int
	roots      []int
	prs        []github.PR
	failedRead int
}

func dependencyIssue(n int, labels ...string) github.Issue {
	i := github.Issue{
		ID: 1000 - int64(n), Number: n, Title: fmt.Sprintf("issue %d", n), State: "open",
		HTMLURL: fmt.Sprintf("https://github.com/o/r/issues/%d", n), User: github.User{Login: "me"},
	}
	for _, label := range labels {
		i.Labels = append(i.Labels, github.Label{Name: label})
	}
	return i
}

func dependencyPR(n int, repo string) github.PR {
	p := github.PR{Number: n + 500, State: "open"}
	p.Head.Ref = branchName(n)
	p.Head.Repo.FullName = repo
	return p
}

func (f *dependencyFixture) issue(key int) github.Issue {
	i, ok := f.nodes[key]
	if !ok {
		f.t.Fatalf("unknown fixture issue %d", key)
	}
	i.Dependencies.BlockedBy = len(f.links[key])
	return i
}

func (f *dependencyFixture) graphNode(key int) map[string]any {
	i := f.issue(key)
	return map[string]any{
		"fullDatabaseId": strconv.FormatInt(i.ID, 10),
		"number":         i.Number, "title": i.Title, "state": "OPEN", "url": i.HTMLURL,
		"author":                   map[string]any{"__typename": "User", "login": i.User.Login},
		"labels":                   map[string]any{"nodes": i.Labels},
		"issueDependenciesSummary": map[string]int{"blockedBy": i.Dependencies.BlockedBy},
	}
}

func (f *dependencyFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	out := func(v any) {
		if err := json.NewEncoder(rec).Encode(v); err != nil {
			f.t.Fatal(err)
		}
	}

	switch {
	case r.Method == "POST" && r.URL.Path == "/graphql":
		var req struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			f.t.Fatal(err)
		}
		if !strings.HasPrefix(strings.TrimSpace(req.Query), "query(") || !strings.Contains(req.Query, "issueDependenciesSummary") {
			f.t.Fatalf("unexpected GraphQL operation: %s", req.Query)
		}
		nodes := make([]map[string]any, 0, len(f.roots))
		for _, root := range f.roots {
			node := f.graphNode(root)
			blockers := make([]map[string]any, 0, len(f.links[root]))
			for _, b := range f.links[root] {
				blockers = append(blockers, f.graphNode(b))
			}
			node["blockedBy"] = map[string]any{"nodes": blockers}
			nodes = append(nodes, node)
		}
		out(map[string]any{"data": map[string]any{
			"repository": map[string]any{"issues": map[string]any{"nodes": nodes}},
		}})
	case r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls":
		out(f.prs)
	case r.Method == "GET":
		var n int
		if _, err := fmt.Sscanf(r.URL.Path, "/repos/o/r/issues/%d/dependencies/blocked_by", &n); err != nil {
			f.t.Fatalf("unexpected GET %s", r.URL.Path)
		}
		if n == f.failedRead {
			rec.WriteHeader(http.StatusInternalServerError)
			out(map[string]string{"message": "injected blocker read failure"})
			break
		}
		blockers := make([]github.Issue, 0, len(f.links[n]))
		for _, b := range f.links[n] {
			blockers = append(blockers, f.issue(b))
		}
		out(blockers)
	default:
		f.t.Fatalf("unexpected GitHub write: %s %s", r.Method, r.URL.Path)
	}
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

func (f *dependencyFixture) kindling() (*Kindling, *bytes.Buffer) {
	f.t.Helper()
	f.t.Setenv("GH_CONFIG_DIR", f.t.TempDir())
	f.t.Setenv("GH_HOST", "")
	f.t.Setenv("GH_TOKEN", "test")
	gh, err := github.New("o/r", f)
	if err != nil {
		f.t.Fatal(err)
	}
	cfg := &config.Config{Repo: "o/r", Slots: 2, Issues: config.Issues{
		Labels: []string{"task"}, Exclude: []string{"kindling/skip", "no-work"},
		DesignLabel: "ready/design", DesignKind: "type/design", SpikeLabel: "type/spike",
	}}
	var warnings bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&warnings, &slog.HandlerOptions{Level: slog.LevelWarn}))
	s := New(cfg, gh, nil, log)
	s.authors = []string{"me"}
	return s, &warnings
}

func assertDependencyReport(t *testing.T, got Status, stalled bool, ends, cycles []string) {
	t.Helper()
	if got.Stalled != stalled || !slices.Equal(got.DeadEnds, ends) || !slices.Equal(got.Cycles, cycles) {
		t.Fatalf("report = stalled %t, dead ends %q, cycles %q; want stalled %t, dead ends %q, cycles %q",
			got.Stalled, got.DeadEnds, got.Cycles, stalled, ends, cycles)
	}
}

// A classifier based only on labels misses admission, holds and selected
// design blockers. Grouped transitive roots also differ from the link targets.
func TestResyncClassifiesDeadEnds(t *testing.T) {
	f := dependencyFixture{
		t: t, roots: []int{7, 3, 1, 2},
		nodes: map[int]github.Issue{
			1: dependencyIssue(1, "task"), 2: dependencyIssue(2, "task"), 3: dependencyIssue(3, "task"),
			4: dependencyIssue(4, "ready/design", "type/design"), 7: dependencyIssue(7, "task", labelActionNeeded),
			10: dependencyIssue(10, "no-work", "kindling/skip"), 11: dependencyIssue(11, "type/design"),
			12: dependencyIssue(12), 13: dependencyIssue(13, "type/spike"), 14: dependencyIssue(14),
			15: dependencyIssue(15, "kindling/skip"), 16: dependencyIssue(16, "kindling/skip"),
		},
		links: map[int][]int{
			1: {2, 4, 7, 13, 14}, 2: {10}, 3: {10}, 4: {11, 12}, 7: {15}, 10: {16},
		},
	}
	unadmitted := f.nodes[14]
	unadmitted.User.Login = "stranger"
	f.nodes[14] = unadmitted
	s, _ := f.kindling()
	s.resync(t.Context())
	st := s.snapshot()
	assertDependencyReport(t, st, true, []string{
		"#7: held; holds up #1; resolve the hold",
		"#10: excluded by kindling/skip; holds up #1, #2, #3; remove kindling/skip",
		"#11: design issue lacks ready/design; holds up #1, #4; add ready/design",
		"#12: not selected; holds up #1, #4; remove the blocked-by link from #4",
		"#13: spike; holds up #1; do the issue by hand",
		"#14: author not admitted; holds up #1; do the issue by hand",
		"#15: excluded by kindling/skip; holds up #7; remove kindling/skip",
	}, nil)

	reasons := map[int]string{}
	for _, i := range st.Issues {
		reasons[i.Number] = i.Reason
	}
	for n, want := range map[int][]string{
		1: {"blocked by ", "#4 (issue 4)", "issue 7; held", "issue 13; spike", "issue 14; author not admitted"},
		2: {"blocked by ", "issue 10; excluded by kindling/skip"},
		4: {"blocked by ", "issue 11; design issue lacks ready/design", "issue 12; not selected"},
	} {
		for _, fragment := range want {
			if !strings.Contains(reasons[n], fragment) {
				t.Errorf("issue #%d reason %q is missing %q", n, reasons[n], fragment)
			}
		}
	}
}

// Local activity stops expansion. An open fork PR and a same-numbered
// issue in another repository cannot satisfy a local dependency.
func TestResyncProgressAndRepositoryIdentity(t *testing.T) {
	f := dependencyFixture{
		t: t, roots: []int{3, 4, 10},
		nodes: map[int]github.Issue{
			3: dependencyIssue(3, "task"), 4: dependencyIssue(4, "task"), 10: dependencyIssue(10, "task", "kindling/skip"),
			11: dependencyIssue(11, "type/spike"), 12: dependencyIssue(12, "kindling/skip"),
			18: dependencyIssue(18, "kindling/skip"), 19: dependencyIssue(19, "kindling/skip"),
			103: {ID: 9001, Number: 3, Title: "external", State: "open", HTMLURL: "https://github.com/upstream/project/issues/3"},
		},
		links: map[int][]int{3: {103, 4, 10, 11, 12}, 4: {18}, 10: {18}, 11: {19}},
		prs:   []github.PR{dependencyPR(11, "O/R"), dependencyPR(12, "o/fork")},
	}
	s, _ := f.kindling()
	s.running[4] = &job{Kind: "review"}
	s.running[10] = &job{Kind: "triage"}
	s.resync(t.Context())

	const external = "upstream/project#3: external issue is not selected; holds up #3; remove the blocked-by link from #3"
	const forkBlocked = "#12: excluded by kindling/skip; holds up #3; remove kindling/skip"
	assertDependencyReport(t, s.snapshot(), false, []string{forkBlocked, external}, nil)

	delete(s.running, 4)
	delete(s.running, 10)
	s.resync(t.Context())
	ends := []string{
		"#10: excluded by kindling/skip; holds up #3; remove kindling/skip",
		forkBlocked, "#18: excluded by kindling/skip; holds up #3, #4; remove kindling/skip", external,
	}
	assertDependencyReport(t, s.snapshot(), true, ends, nil)

	s.running[99] = &job{Kind: "free-running"}
	s.resync(t.Context())
	st := s.snapshot()
	if st.SlotsUsed != 0 {
		t.Fatalf("fixture uses %d slots, want an unslotted job", st.SlotsUsed)
	}
	assertDependencyReport(t, st, false, ends, nil)

	delete(s.running, 99)
	f.prs = append(f.prs, dependencyPR(3, "o/r"))
	s.resync(t.Context())
	assertDependencyReport(t, s.snapshot(), false, []string{"#18: excluded by kindling/skip; holds up #4; remove kindling/skip"}, nil)

	f.roots = nil
	s.resync(t.Context())
	assertDependencyReport(t, s.snapshot(), false, nil, nil)
}

// An incomplete pass cannot clear stalled or replace warning history. Changed
// lines warn again by identity, and rediscovering the same lines stays quiet.
func TestResyncDependencyWarnings(t *testing.T) {
	f := dependencyFixture{
		t: t, roots: []int{7, 3, 5},
		nodes: map[int]github.Issue{
			3: dependencyIssue(3, "task"), 5: dependencyIssue(5, "task"), 7: dependencyIssue(7, "task"),
			8: dependencyIssue(8, "task"), 9: dependencyIssue(9, "ready/design"),
			15: dependencyIssue(15, "kindling/skip"),
		},
		links: map[int][]int{3: {5, 15}, 5: {7}, 7: {3}, 9: {15}},
	}
	s, warnings := f.kindling()
	ctx := t.Context()
	const stalledLine = "selection stalled"
	const oldEnd = "#15: excluded by kindling/skip; holds up #3, #5, #7; remove kindling/skip"
	const oldCycle = "#3 is blocked by #5; #5 is blocked by #7; #7 is blocked by #3"
	s.resync(ctx)
	assertDependencyReport(t, s.snapshot(), true, []string{oldEnd}, []string{oldCycle})

	f.failedRead = 9
	f.links[3] = []int{5, 7, 9}
	f.roots = append(f.roots, 8)
	s.resync(ctx)
	partial := s.snapshot()
	assertDependencyReport(t, partial, true, []string{oldEnd}, []string{oldCycle})
	if !slices.ContainsFunc(partial.Issues, func(i IssueState) bool { return i.Number == 9 && i.Reason == "blocked by 1 open issues" }) {
		t.Errorf("failed blocker read did not leave a count in issue #9's status: %+v", partial.Issues)
	}

	f.failedRead = 0
	f.links[3] = []int{5, 15}
	f.roots = []int{7, 3, 5}
	s.resync(ctx)
	assertDependencyReport(t, s.snapshot(), true, []string{oldEnd}, []string{oldCycle})

	f.nodes[15] = dependencyIssue(15, "no-work")
	f.links[3] = []int{7, 5, 15}
	const newEnd = "#15: excluded by no-work; holds up #3, #5, #7; remove no-work"
	const newCycle = "#3 is blocked by #5; #3 is blocked by #7; #5 is blocked by #7; #7 is blocked by #3"
	s.resync(ctx)
	assertDependencyReport(t, s.snapshot(), true, []string{newEnd}, []string{newCycle})

	f.roots = []int{8}
	s.resync(ctx)
	assertDependencyReport(t, s.snapshot(), false, nil, nil)
	f.roots = []int{7, 3, 5}
	s.resync(ctx)
	assertDependencyReport(t, s.snapshot(), true, []string{newEnd}, []string{newCycle})

	var got []string
	for _, raw := range strings.Split(strings.TrimSpace(warnings.String()), "\n") {
		var entry struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}
		if err := json.Unmarshal([]byte(raw), &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Level == "WARN" {
			got = append(got, entry.Msg)
		}
	}
	want := []string{stalledLine, oldEnd, oldCycle, newEnd, newCycle, stalledLine}
	if !slices.Equal(got, want) {
		t.Errorf("warnings = %q, want %q", got, want)
	}
}
