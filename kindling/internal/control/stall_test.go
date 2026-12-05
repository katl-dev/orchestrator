package control

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

var stallConfig = config.Issues{
	Labels: []string{"kind/task"}, Exclude: []string{"kindling/skip"},
	DesignLabel: "kindling/design", DesignKind: "kind/design", SpikeLabel: "kind/spike",
}

// node is one open issue of a fake graph.
type node struct {
	n        int
	labels   []string
	blockers []int
	author   string // "" means an admitted one
	pr       bool
}

func task(n int, blockers ...int) node {
	return node{n: n, labels: []string{"kind/task"}, blockers: blockers}
}

// graphOf gives stallsOf what a resync would read of nodes: those carrying
// kind/task are listed, and the rest are seen only as blockers.
func graphOf(s *Kindling, nodes ...node) stallReport {
	listed, blockersOf, withPR := readOf(nodes...)
	selected := map[int]bool{}
	for _, i := range listed {
		selected[i.Number] = s.selects(i)
	}
	return s.stallsOf(listed, selected, blockersOf, withPR)
}

// readOf is what GitHub would return of nodes.
func readOf(nodes ...node) ([]github.Issue, map[int][]github.Issue, map[int]bool) {
	all := map[int]github.Issue{}
	for _, x := range nodes {
		i := github.Issue{Number: x.n, Title: "Issue " + strconv.Itoa(x.n), State: "open", User: github.User{Login: "me"}}
		if x.author != "" {
			i.User.Login = x.author
		}
		for _, l := range x.labels {
			i.Labels = append(i.Labels, github.Label{Name: l})
		}
		i.Dependencies.BlockedBy = len(x.blockers)
		all[x.n] = i
	}
	var listed []github.Issue
	withPR, blockersOf := map[int]bool{}, map[int][]github.Issue{}
	for _, x := range nodes {
		withPR[x.n] = x.pr
		if !slices.Contains(x.labels, "kind/task") {
			continue
		}
		listed = append(listed, all[x.n])
		for _, b := range x.blockers {
			blockersOf[x.n] = append(blockersOf[x.n], all[b])
		}
	}
	return listed, blockersOf, withPR
}

func stallKindling() *Kindling {
	return &Kindling{cfg: &config.Config{Issues: stallConfig}, authors: []string{"me"}}
}

func TestDeadEndKinds(t *testing.T) {
	for name, tt := range map[string]struct {
		end                  node
		kind, reason, action string
	}{
		"skipped": {
			node{n: 13, labels: []string{"kind/task", "kindling/skip"}},
			"excluded", "carries `kindling/skip`", "remove `kindling/skip` from #13",
		},
		"unlabelled design": {
			node{n: 13, labels: []string{"kind/design"}},
			"design", "without `kindling/design`", "add `kindling/design` to #13",
		},
		"spike": {
			node{n: 13, labels: []string{"kind/spike"}},
			"spike", "does not work spikes yet", "do #13 by hand and close it",
		},
		"outsider's": {
			node{n: 13, labels: []string{"kind/task"}, author: "someone"},
			"unadmitted", "opened by @someone", "do #13 by hand and close it",
		},
		"unselected": {
			node{n: 13, labels: []string{"area/x"}},
			"unselected", "lacks `kind/task`", "remove the blocked-by link from #13 on #26",
		},
	} {
		t.Run(name, func(t *testing.T) {
			// #25 reaches the dead end only through #26.
			r := graphOf(stallKindling(), task(25, 26), task(26, 13), tt.end)
			if len(r.deadEnds) != 1 {
				t.Fatalf("dead ends %+v", r.deadEnds)
			}
			d := r.deadEnds[0]
			if d.Number != 13 || d.Kind != tt.kind || !strings.Contains(d.Reason, tt.reason) || d.Action != tt.action {
				t.Errorf("dead end %+v", d)
			}
			if !slices.Equal(d.Holds, []int{25, 26}) || d.Raise != 25 || r.ready {
				t.Errorf("holds %v, raised on %d, ready %v", d.Holds, d.Raise, r.ready)
			}
		})
	}
}

func TestOneStatementPerDeadEnd(t *testing.T) {
	r := graphOf(stallKindling(), task(31, 13), task(25, 13), task(30, 13),
		node{n: 13, labels: []string{"kind/task", "kindling/skip"}})
	if len(r.deadEnds) != 1 || !slices.Equal(r.deadEnds[0].Holds, []int{25, 30, 31}) {
		t.Fatalf("dead ends %+v", r.deadEnds)
	}
	if len(r.raise) != 1 || len(r.raise[25]) != 1 {
		t.Fatalf("raise %+v", r.raise)
	}
	st := r.raise[25][0]
	for _, want := range []string{"#25 (", "#30 (", "#31 ("} {
		if !strings.Contains(st.Blocks, want) {
			t.Errorf("statement lacks %q: %s", want, st.Blocks)
		}
	}
	if st.Key != "dead-end:13" || st.Cause != causeDeadEnd || !strings.Contains(st.Do, "remove `kindling/skip` from #13") {
		t.Errorf("statement %+v", st)
	}
}

func TestResolvingBlockersAreNotReported(t *testing.T) {
	skip := node{n: 13, labels: []string{"kind/task", "kindling/skip"}}
	// #26 is in CI or held for the maintainer's merge, #27 is being worked.
	withPR := task(26, 13)
	withPR.pr = true
	r := graphOf(stallKindling(), task(25, 26, 27), withPR, task(27), skip)
	if len(r.deadEnds) != 0 || len(r.cycles) != 0 || !r.ready {
		t.Errorf("report %+v", r)
	}
}

// A statement holds its issue, which must not make the issues behind that one
// raise in turn.
func TestHeldDeadEndIsNotRaised(t *testing.T) {
	held := task(25, 13)
	held.labels = append(held.labels, labelActionNeeded)
	r := graphOf(stallKindling(), task(30, 25), held, node{n: 13, labels: []string{"kind/task", "kindling/skip"}})
	if len(r.raise[30]) != 0 {
		t.Errorf("raise %+v", r.raise)
	}
	if k := slices.IndexFunc(r.deadEnds, func(d DeadEndState) bool { return d.Number == 25 }); k < 0 || r.deadEnds[k].Kind != "held" || r.deadEnds[k].Raise != 0 {
		t.Errorf("dead ends %+v", r.deadEnds)
	}
}

func TestStalled(t *testing.T) {
	skip := node{n: 13, labels: []string{"kind/task", "kindling/skip"}}
	for name, tt := range map[string]struct {
		nodes   []node
		running bool
		want    bool
	}{
		"every selected issue is idle": {[]node{task(25, 13), task(30, 25), skip}, false, true},
		"one has a pull request":       {[]node{task(25, 13), {n: 30, labels: []string{"kind/task"}, pr: true}, skip}, false, false},
		"one is ready":                 {[]node{task(25, 13), task(30), skip}, false, false},
		"a job is in flight":           {[]node{task(25, 13), skip}, true, false},
		"nothing is selected":          {[]node{skip}, false, false},
	} {
		s := stallKindling()
		s.log, s.running = slog.New(slog.DiscardHandler), map[int]*job{}
		if tt.running {
			s.running[1] = &job{}
		}
		s.recordStalls(graphOf(s, tt.nodes...))
		if got := s.snapshot().Stalled; got != tt.want {
			t.Errorf("%s: stalled = %v", name, got)
		}
	}
}

func TestStallsAreLoggedOnce(t *testing.T) {
	var out bytes.Buffer
	s := stallKindling()
	s.log = slog.New(slog.NewTextHandler(&out, nil))
	nodes := []node{task(3, 5), task(5, 7), task(7, 3), task(25, 13), {n: 13, labels: []string{"kind/spike"}}}
	s.recordStalls(graphOf(s, nodes...))
	s.recordStalls(graphOf(s, nodes...))
	for _, msg := range []string{`msg="dead end"`, `msg="dependency cycle"`, `msg="selection stalled"`} {
		if got := strings.Count(out.String(), msg); got != 1 {
			t.Errorf("%s logged %d times:\n%s", msg, got, &out)
		}
	}
}

// stalledFixture records the report a resync would make of #7 and its
// blockers.
func stalledFixture(t *testing.T, nodes ...node) *fixture {
	t.Helper()
	f := newFixture(t)
	f.s.cfg.Issues = stallConfig
	f.s.recordStalls(graphOf(f.s, nodes...))
	f.edit(func(st *ghState) {
		st.Issue.User.Login = "me"
		st.Graph, st.GraphBlockers, _ = readOf(nodes...)
		for _, b := range nodes[0].blockers {
			st.Blockers = append(st.Blockers, github.Issue{Number: b, State: "open", User: github.User{Login: "me"}})
		}
	})
	return f
}

func skippedBlocker(t *testing.T) *fixture {
	return stalledFixture(t, task(7, 13), task(30, 13), task(31, 13), node{n: 13, labels: []string{"kind/task", "kindling/skip"}})
}

func TestDeadEndIsRaisedOnce(t *testing.T) {
	f := skippedBlocker(t)
	if got := f.next(); got.kind != actEscalate || got.statement.Cause != causeDeadEnd {
		t.Fatalf("next = %v (%s)", got.kind, got.reason)
	}
	if len(f.s.stallsFor(30)) != 0 || len(f.s.stallsFor(31)) != 0 {
		t.Error("raised on more than the lowest-numbered issue")
	}
	f.must()
	f.must()
	if len(f.statements()) != 1 || !slices.Equal(f.labels(), []string{labelActionNeeded}) || f.outcomes() != "escalated" {
		t.Fatalf("%d statements, labels %q, ledger %q", len(f.statements()), f.labels(), f.outcomes())
	}
	for _, want := range []string{"#7 (", "#30 (", "#31 ("} {
		if !strings.Contains(f.statements()[0], want) {
			t.Errorf("statement lacks %q:\n%s", want, f.statements()[0])
		}
	}

	f.removeLabel(labelActionNeeded)
	f.must()
	writes := len(f.state().Writes)
	f.must()
	f.must()
	if len(f.statements()) != 1 || len(f.labels()) != 0 || f.outcomes() != "escalated released" || len(f.state().Writes) != writes {
		t.Errorf("after release: %d statements, labels %q, ledger %q", len(f.statements()), f.labels(), f.outcomes())
	}
	if got := f.s.unraisedStalls(); len(got) != 0 {
		t.Errorf("still queued to raise: %v", got)
	}
	if len(f.s.snapshot().DeadEnds) != 1 {
		t.Error("a released dead end left the status")
	}
}

func TestCycleIsRaisedOnce(t *testing.T) {
	f := stalledFixture(t, task(7, 8), task(8, 9), task(9, 7))
	cycles := f.s.snapshot().Cycles
	if len(cycles) != 1 || cycles[0].Text != "#7 is blocked by #8; #8 is blocked by #9; #9 is blocked by #7" {
		t.Fatalf("cycles %+v", cycles)
	}
	f.must()
	f.must()
	if len(f.statements()) != 1 || !slices.Equal(f.labels(), []string{labelActionNeeded}) || f.outcomes() != "escalated" {
		t.Fatalf("%d statements, labels %q, ledger %q", len(f.statements()), f.labels(), f.outcomes())
	}
	if st := f.ledger()[0].Statement; st.Cause != causeCycle || st.Key != "cycle:7,8,9" {
		t.Errorf("recorded %+v", st)
	}
	f.removeLabel(labelActionNeeded)
	f.must()
	f.must()
	if len(f.statements()) != 1 || len(f.labels()) != 0 {
		t.Errorf("after release: %d statements, labels %q", len(f.statements()), f.labels())
	}
}

func TestStaleReportRaisesNothing(t *testing.T) {
	f := skippedBlocker(t)
	f.edit(func(st *ghState) { st.Blockers = nil })
	if got := f.next(); got.kind == actEscalate {
		t.Errorf("next = %v (%s)", got.kind, got.reason)
	}
}

func TestRaisingADeadEndRepeats(t *testing.T) {
	for at := 1; at <= 3; at++ {
		for _, lost := range []bool{false, true} {
			t.Run(strconv.Itoa(at)+" lost="+strconv.FormatBool(lost), func(t *testing.T) {
				f := skippedBlocker(t)
				f.edit(func(st *ghState) { st.FailAt, st.Lost = at, lost })
				if err := f.reconcile(); err == nil {
					t.Fatalf("write %d did not fail: %q", at, f.state().Writes)
				}
				f.must()
				f.must()
				if len(f.statements()) != 1 || !slices.Equal(f.labels(), []string{labelActionNeeded}) || f.outcomes() != "escalated" {
					t.Fatalf("%d statements, labels %q, ledger %q", len(f.statements()), f.labels(), f.outcomes())
				}
				if st := f.ledger()[0].Statement; st.Key != "dead-end:13" {
					t.Errorf("recorded statement %+v", st)
				}
			})
		}
	}
}

// resyncAndReconcile runs a pass as the main loop does, reconciling only what
// the resync and the steps it takes queue.
func (f *fixture) resyncAndReconcile() {
	f.t.Helper()
	f.s.resync(context.Background())
	for f.s.queue.len() > 0 {
		if n, _ := f.s.queue.get(context.Background()); n == 7 {
			f.must()
		}
	}
}

func TestResyncRecordsTheReleaseOfABlockedIssue(t *testing.T) {
	f := skippedBlocker(t)
	f.resyncAndReconcile()
	f.resyncAndReconcile()
	if len(f.statements()) != 1 || f.outcomes() != "escalated" {
		t.Fatalf("%d statements, ledger %q", len(f.statements()), f.outcomes())
	}
	f.removeLabel(labelActionNeeded)
	f.resyncAndReconcile()
	f.resyncAndReconcile()
	if len(f.statements()) != 1 || len(f.labels()) != 0 || f.outcomes() != "escalated released" {
		t.Errorf("%d statements, labels %q, ledger %q", len(f.statements()), f.labels(), f.outcomes())
	}
}

func TestChangedGraphRaisesNothing(t *testing.T) {
	for name, change := range map[string]func(*ghState){
		"the dead end is no longer skipped": func(st *ghState) {
			unskip := func(issues []github.Issue) {
				for i := range issues {
					if issues[i].Number == 13 {
						issues[i].Labels = []github.Label{{Name: "kind/task"}}
					}
				}
			}
			unskip(st.Graph)
			for _, blockers := range st.GraphBlockers {
				unskip(blockers)
			}
		},
		"another blocker remains": func(st *ghState) {
			other := github.Issue{Number: 14, State: "open", User: github.User{Login: "me"}, Labels: []github.Label{{Name: "kind/task"}}}
			st.Graph = []github.Issue{st.Graph[0], other}
			st.GraphBlockers = map[int][]github.Issue{7: {other}}
			st.Blockers = []github.Issue{other}
		},
		"the target is now skipped": func(st *ghState) {
			st.Issue.Labels = []github.Label{{Name: "kindling/skip"}}
		},
		"the graph cannot be read": func(st *ghState) { st.Graph = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := skippedBlocker(t)
			f.edit(change)
			// A graph that cannot be read is an error; either way nothing is written.
			_ = f.reconcile()
			if w := f.state().Writes; len(w) != 0 {
				t.Errorf("writes = %q", w)
			}
		})
	}
}

func TestFailedPassKeepsTheReportButRaisesNothing(t *testing.T) {
	f := skippedBlocker(t)
	f.edit(func(st *ghState) { st.Graph = nil })
	f.s.resync(context.Background())
	if len(f.s.stallsFor(7)) != 0 || len(f.s.snapshot().DeadEnds) != 1 {
		t.Errorf("raise %v, dead ends %v", f.s.stallsFor(7), f.s.snapshot().DeadEnds)
	}
}

// Two statements raised from one ledger state share their Raised time; the
// recovered hold is the one that was applied.
func TestRecoveryRecordsTheAppliedStall(t *testing.T) {
	f := skippedBlocker(t)
	f.edit(func(st *ghState) { st.FailAt = 2 }) // the label
	if err := f.reconcile(); err == nil {
		t.Fatal("the label write did not fail")
	}
	nodes := []node{task(7, 14), {n: 14, labels: []string{"kind/task", "kindling/skip"}}}
	f.s.recordStalls(graphOf(f.s, nodes...))
	f.edit(func(st *ghState) {
		st.Graph, st.GraphBlockers, _ = readOf(nodes...)
		st.Blockers = st.GraphBlockers[7]
		st.FailAt = 5 // the ledger, after a second comment and the label
	})
	if err := f.reconcile(); err == nil {
		t.Fatalf("the ledger write did not fail: %q", f.state().Writes)
	}
	f.must()
	if f.outcomes() != "escalated" || f.ledger()[0].Statement.Key != "dead-end:14" {
		t.Errorf("ledger %+v", f.ledger())
	}
}

func TestBlockerWithAJobIsNotADeadEnd(t *testing.T) {
	s := stallKindling()
	s.running = map[int]*job{13: {}}
	r := graphOf(s, task(25, 13), node{n: 13, labels: []string{"kind/task", "kindling/skip"}})
	if len(r.deadEnds) != 0 {
		t.Errorf("dead ends %+v", r.deadEnds)
	}
}

func TestStatementWithholdsAnOutsidersTitle(t *testing.T) {
	for name, labels := range map[string][]string{
		"unadmitted":       {"kind/task"},
		"and also skipped": {"kind/task", "kindling/skip"},
	} {
		r := graphOf(stallKindling(), task(25, 13), node{n: 13, labels: labels, author: "someone"})
		if st := r.raise[25][0]; strings.Contains(st.Blocks, "Issue 13") || !strings.Contains(st.Blocks, "Issue 25") {
			t.Errorf("%s: %s", name, st.Blocks)
		}
	}
}

func TestExternalBlockerIsNotTheLocalIssue(t *testing.T) {
	s := stallKindling()
	s.cfg.Repo = "o/r"
	local := github.Issue{Number: 25, State: "open", User: github.User{Login: "me"}, Dependencies: github.Dependencies{BlockedBy: 1}}
	external := local
	external.RepositoryURL = "https://api.github.com/repos/other/repo"
	r := s.stallsOf([]github.Issue{local}, map[int]bool{25: true}, map[int][]github.Issue{25: {external}}, nil)
	if len(r.cycles) != 0 || len(r.deadEnds) != 1 || r.deadEnds[0].Name() != "other/repo#25" {
		t.Fatalf("report %+v", r)
	}
	if st := r.raise[25]; len(st) != 1 || st[0].Key != "dead-end:other/repo#25" || !strings.Contains(st[0].Do, "do `other/repo#25` by hand") {
		t.Errorf("raise %+v", r.raise)
	}
}

// The release is recorded even when what was raised has since cleared.
func TestResyncRecordsAReleaseWhoseCauseIsGone(t *testing.T) {
	f := skippedBlocker(t)
	f.resyncAndReconcile()
	f.resyncAndReconcile()
	f.edit(func(st *ghState) {
		other := github.Issue{Number: 14, State: "open", User: github.User{Login: "me"}, Labels: []github.Label{{Name: "kind/task"}}}
		st.Graph = []github.Issue{st.Graph[0], other}
		st.GraphBlockers = map[int][]github.Issue{7: {other}}
		st.Blockers = []github.Issue{other}
	})
	f.removeLabel(labelActionNeeded)
	f.resyncAndReconcile()
	if f.outcomes() != "escalated released" {
		t.Errorf("ledger %q", f.outcomes())
	}
}

func TestExcludedTargetIsLeftAlone(t *testing.T) {
	f := skippedBlocker(t)
	f.edit(func(st *ghState) {
		st.Issue.Labels = []github.Label{{Name: "kindling/skip"}}
		st.Blockers = nil
	})
	f.must()
	if st := f.s.snapshot().Issues; len(st) != 1 || st[0].Action != actNone.String() || len(f.state().Writes) != 0 {
		t.Errorf("status %+v, writes %q", st, f.state().Writes)
	}
}

// A statement already posted for a dead end is found again by its key, brought
// up to date, and is the one recorded.
func TestRetryReusesTheStatementOfItsKey(t *testing.T) {
	f := skippedBlocker(t)
	attempt := func(failAt int, nodes ...node) {
		t.Helper()
		f.s.recordStalls(graphOf(f.s, nodes...))
		f.edit(func(st *ghState) {
			st.Graph, st.GraphBlockers, _ = readOf(nodes...)
			st.Blockers = st.GraphBlockers[7]
			st.FailAt = len(st.Writes) + failAt
		})
		if err := f.reconcile(); err == nil {
			t.Fatalf("no write failed: %q", f.state().Writes)
		}
	}
	skipped := func(n int) []node {
		return []node{task(7, n), {n: n, labels: []string{"kind/task", "kindling/skip"}}}
	}
	attempt(2, skipped(13)...) // the label
	attempt(2, skipped(14)...) // the label
	// #13 is now a design issue, and the ledger write fails.
	attempt(3, task(7, 13), node{n: 13, labels: []string{"kind/design"}})
	f.must()
	if len(f.statements()) != 2 || f.outcomes() != "escalated" {
		t.Fatalf("%d statements, ledger %q", len(f.statements()), f.outcomes())
	}
	if st := f.ledger()[0].Statement; st.Key != "dead-end:13" || !strings.Contains(st.Do, "add `kindling/design`") {
		t.Errorf("recorded %+v", st)
	}
}
