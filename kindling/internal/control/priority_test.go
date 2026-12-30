package control

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/triage"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func priorityFixture(t *testing.T, labels ...string) *fixture {
	t.Helper()
	return setupPriorityFixture(newFixture(t, labels...))
}

func setupPriorityFixture(f *fixture) *fixture {
	f.s.setSlots(1)
	f.s.config().Issues = config.Issues{Labels: []string{issue.LabelTask}, DesignLabel: "kind/design", SpikeLabel: "kind/spike", Exclude: []string{"kindling/skip"}}
	f.edit(func(st *githubtest.State) {
		st.ListGraph = true
		st.Issue.ID, st.Issue.User.Login = 7000, "me"
	})
	return f
}

// nextPriorityIssue dequeues for a test that runs one pass at a time, so asking
// for the next issue ends the pass in hand. Otherwise a test that polls the
// same issue again would wait on its own unfinished pass.
func nextPriorityIssue(t *testing.T, ctx context.Context, s *Kindling) int {
	t.Helper()
	for _, current := range s.sched.Snapshot().Current {
		s.sched.Done(current)
	}
	n, ok := s.sched.Next(ctx)
	if !ok {
		t.Fatal("queue did not return an issue")
	}
	return n
}

// Reject direct-only inheritance, inheritance from just selected work, stale
// promotions, and cross-repository dependencies and parents sharing local
// numbers. An unreadable lineage must also leave the rest of the queue usable.
func TestResyncInheritsPriorityFromUnselectedWaiters(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.s.setSlots(0)
	f.record(decidetest.FailedRow(config.RoleImplementer, "", decidetest.WithStarted(time.Now())))
	f.must() // reconcile observes issue 7's ledger
	f.add(githubtest.Prioritised(githubtest.Labelled(11, issue.LabelTask), "p2"))
	f.add(githubtest.Prioritised(githubtest.Labelled(12, issue.LabelTask), "p1"))
	f.add(githubtest.Labelled(13, issue.LabelTask))
	f.add(githubtest.Prioritised(githubtest.Labelled(14), "p0"))
	f.add(githubtest.Prioritised(githubtest.Labelled(15), "p0"))
	f.add(githubtest.Labelled(16))
	f.add(githubtest.Prioritised(githubtest.Labelled(17), "p0"))
	f.add(githubtest.Labelled(18))
	f.edit(func(st *githubtest.State) {
		st.Edges = map[int][]int{14: {13}, 13: {11}, 16: {12}}
		st.Parents = map[int]int{15: 16, 17: 99, 18: 98}
		st.ParentRepos = map[int]string{15: "other/repo", 17: "other/repo"}
		st.ForeignBlockers = map[int][]github.Issue{14: {{Number: 7, ID: 9999, State: "open", RepositoryURL: "https://api.github.com/repos/other/repo"}}}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	checkOrder := func(want ...int) {
		t.Helper()
		f.s.resync(ctx)
		var got []int
		for f.s.queueLen() > 0 {
			n := nextPriorityIssue(t, ctx, f.s)
			got = append(got, n)
			f.s.sched.Done(n)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("queue order %v, want %v", got, want)
		}
	}
	checkOrder(11, 7, 12)

	f.edit(func(st *githubtest.State) { st.Update(14, func(i *github.Issue) { i.FieldValues = nil }) })
	checkOrder(7, 12, 11)
	st := f.state()
	if len(st.Writes) != 0 {
		t.Errorf("resync changed tracker state: writes %v", st.Writes)
	}
}

// priorityHarness can gate a real fake child and emit usage before it has a
// result. Each script's stream is independent of the other launches.
type priorityHarness struct {
	prepare func(int, agent.Spec) (string, error)
}

func (priorityHarness) Name() string                     { return "two" }
func (priorityHarness) Capabilities() agent.Capabilities { return agent.Capabilities{Resume: true} }

func (h priorityHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	if bytes.Equal(spec.ResultSchema, triage.Schema) {
		return agent.Launch{Argv: []string{"printf", "%s\n", `{"action":"maintainer","reason":"Resolve the author's question."}`}}, nil
	}
	var n int
	if _, err := fmt.Sscanf(spec.Brief, "# Issue #%d:", &n); err != nil {
		return agent.Launch{}, err
	}
	script, err := h.prepare(n, spec)
	return agent.Launch{Argv: []string{"bash", "-ec", script}}, err
}

func (priorityHarness) Decode(stream io.Reader, emit func(agent.Event) error) error {
	lines := bufio.NewScanner(stream)
	for lines.Scan() {
		line := lines.Text()
		if session, ok := strings.CutPrefix(line, "session "); ok {
			if err := emit(agent.Event{Kind: agent.EventSession, Session: session}); err != nil {
				return err
			}
		} else if count, ok := strings.CutPrefix(line, "usage "); ok {
			tokens, err := strconv.ParseInt(count, 10, 64)
			if err != nil {
				return err
			}
			if err := emit(agent.Event{Kind: agent.EventUsage, Usage: agent.Usage{Input: tokens}}); err != nil {
				return err
			}
		} else {
			if err := emit(agent.Event{Kind: agent.EventResult, Result: json.RawMessage(line)}); err != nil {
				return err
			}
			if err := emit(agent.Event{Kind: agent.EventEnd}); err != nil {
				return err
			}
		}
	}
	return lines.Err()
}

// Reject queue-only p0, early release before the child exits, p0 interrupting
// p0, and a continuation whose checkout, session or allowance is reset wrongly.
// An interrupted launch must remain visible in the same ledger entry.
func TestP0InterruptsAndContinuesDelivery(t *testing.T) {
	f := priorityFixture(t, issue.LabelTask)
	f.edit(func(st *githubtest.State) { st.Issue.FieldValues = githubtest.PriorityValue("p1") })
	f.s.config().Limits.Attempts, f.s.config().Limits.Rounds = 1, 1
	f.s.config().Models = map[string]config.Model{"two/c": {ID: "test", Price: agent.Price{Input: 1}}}
	f.s.config().Roles = map[string]config.RoleSpec{
		config.RoleImplementer: {Profiles: []string{"two/c/low"}},
		config.RoleTriager:     {Profiles: []string{"two/c/low"}},
	}

	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	blocked := `printf '%s\n' '` + mustTemplated(author.ImplementerResult{Status: "stopped", Need: ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "Waiting for maintainer input", What: "Waiting for maintainer input", Why: "This attempt cannot provide it."}}) + `'`
	var firstP0Launches atomic.Int32
	h := priorityHarness{prepare: func(n int, spec agent.Spec) (string, error) {
		switch n {
		case 7:
			if strings.Contains(spec.Brief, "previous launch was interrupted") {
				if spec.Resume != "" {
					return "", fmt.Errorf("continued a killed session: %s", spec.Resume)
				}
				return `test "$(cat retained.txt)" = 'unique interrupted edit'
printf 'session completed\nusage 7\n'
cat retained.txt > result.txt
printf '%s\n' '` + mustTemplated(author.ImplementerResult{Status: "done", Summary: "Kept the edit.", CommitSubject: "Preserve the edit"}) + `'`, nil

			}
			return fmt.Sprintf(`printf 'unique interrupted edit\n' > retained.txt
printf 'session killed\nusage 5\n'
printf '%%s\n' "$$" > %q
while :; do sleep 0.05; done`, path("lower.pid")), nil
		case 8:
			firstP0Launches.Add(1)
			return fmt.Sprintf(`if kill -0 "$(cat %q)" 2>/dev/null; then exit 1; fi
printf '%%s\n' "$$" > %q
while [ ! -e %q ]; do sleep 0.05; done
touch %q
%s`, path("lower.pid"), path("first.pid"), path("release-first"), path("first-finished"), blocked), nil
		case 9:
			return fmt.Sprintf(`if kill -0 "$(cat %q)" 2>/dev/null; then exit 1; fi
touch %q
%s`, path("first.pid"), path("second-started"), blocked), nil
		default:
			return "", fmt.Errorf("unexpected issue %d", n)
		}
	}}
	f.fakeDelivery(h)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(func() { cancel(); f.s.inflight.Wait() })
	seedPlan := func(n int) {
		t.Helper()
		plan := issue.Plan{Started: time.Now(), Text: "Make the requested edit."}
		if err := f.s.publisher.Record(ctx, n, func(d *issue.Document) {
			issue.AddRecord(&d.Plans, plan, n, issue.KeyMarker(issue.KindPlan, ledger.TimeKey(plan.Started)), renderPlan(plan))
		}); err != nil {
			t.Fatal(err)
		}
	}
	step := func() int {
		t.Helper()
		n := nextPriorityIssue(t, ctx, f.s)
		if err := f.reconcileQueued(ctx, n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	waitForFile := func(name string) {
		t.Helper()
		eventually(t, name, func() bool {
			b, err := os.ReadFile(path(name))
			return err == nil && (len(b) != 0 || !strings.HasSuffix(name, ".pid"))
		})
	}
	addP0 := func(n int) {
		t.Helper()
		f.add(githubtest.Prioritised(githubtest.Labelled(n, issue.LabelTask), "p0"))
		seedPlan(n)
		f.s.resync(ctx)
	}
	seedPlan(7)
	f.s.resync(ctx)
	if got := step(); got != 7 {
		t.Fatalf("first issue = %d, want 7", got)
	}
	waitForFile("lower.pid")

	addP0(8)
	if got := step(); got != 8 {
		t.Fatalf("first p0 issue = %d, want 8", got)
	}
	for step() != 8 { // the released slot requeues the first backlog.P0
	}
	waitForFile("first.pid") // child 8 checks that child 7 was already reaped

	addP0(9)
	for step() != 9 {
	}
	if _, err := os.Stat(path("second-started")); !os.IsNotExist(err) {
		t.Fatalf("second p0 started before the first finished: %v", err)
	}
	if err := os.WriteFile(path("release-first"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	waitForFirstP0 := func() {
		t.Helper()
		eventually(t, "first p0 to finish its job", func() bool {
			f.s.mu.Lock()
			defer f.s.mu.Unlock()
			return f.s.running[8] == nil
		})
	}
	waitForFirstP0()
	if _, err := os.Stat(path("first-finished")); err != nil {
		t.Fatalf("first p0 was interrupted before it finished: %v", err)
	}
	for n := step(); n != 9; n = step() {
		// The first p0 still needs final triage before it hands over its question.
		if n == 8 {
			waitForFirstP0()
		}
	}
	waitForFile("second-started")
	f.s.inflight.Wait()
	if got := firstP0Launches.Load(); got != 1 {
		t.Errorf("the first p0 was launched %d times, want 1", got)
	}

	history := f.ledger()
	if len(history) != 1 || history[0].Role != config.RoleImplementer || history[0].Outcome != ledger.OutcomeDone || history[0].Rounds != 1 {
		t.Fatalf("expected one completed one-round attempt, got %+v", history)
	}
	a := history[0]
	if len(a.Turns) != 2 {
		t.Errorf("attempt recorded %d launches, want the interrupted launch and its replacement", len(a.Turns))
	}
	if a.Session != "completed" || len(a.Usage) != 1 || a.Usage[0].Tokens.Input != 12 {
		t.Errorf("session %q, usage %v, want completed session and all 12 reported tokens", a.Session, a.Usage)
	}
	if got := f.repo.Run(f.repo.Origin, "show", issue.BranchName(7)+":result.txt"); got != "unique interrupted edit" {
		t.Errorf("pushed result %q does not contain the retained edit", got)
	}
}

// Reject selection by the task filter alone, selection of every design, or
// bypassing author admission, exclusion, the maintainer hold or blockers.
// A field-only design must also stay selected when REST omits its field name.
func TestResyncRunsPrioritisedDesigns(t *testing.T) {
	f := priorityFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleDesigner] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.s.config().Roles[config.RoleTriager] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	const design = "kind/design"
	for n, tc := range map[int]struct {
		option string
		labels []string
	}{
		10: {"p0", []string{design}},
		11: {"p1", []string{design}},
		12: {"p3", []string{design}},
		13: {"", []string{design}},
		14: {"p0", []string{design, "kindling/skip"}},
		15: {"p0", []string{design, issue.LabelActionNeeded}},
		17: {"p0", []string{design}},
		18: {"", []string{design}},
		19: {"", []string{issue.LabelTask}},
		20: {"", []string{"unselected"}},
		21: {"", []string{issue.LabelTask}},
		22: {"", []string{"unselected"}},
	} {
		ghIssue := githubtest.Labelled(n, tc.labels...)
		if tc.option != "" {
			ghIssue = githubtest.Prioritised(ghIssue, tc.option)
		}
		if n == 22 {
			ghIssue.Type = typed(issue.TypeEpic) // the parent of #11 and #13
		}
		f.add(ghIssue)
	}
	outsider := githubtest.Prioritised(githubtest.Labelled(16, design), "p0")
	outsider.User.Login = "outsider"
	f.add(outsider)
	f.edit(func(st *githubtest.State) {
		st.StripFieldNames = true
		st.Edges = map[int][]int{17: {20}, 19: {18}, 21: {22}}
		st.Parents = map[int]int{11: 22, 13: 22}
		st.SubIssues = map[int][]github.Issue{22: {st.View(11), st.View(13)}}
	})

	launched := make(chan int, 12)
	f.fakeDelivery(priorityHarness{prepare: func(n int, _ agent.Spec) (string, error) {
		launched <- n
		return `printf '%s\n' '{"status":"stopped","need":{"kind":"prerequisite","summary":"Decision needed","what":"Decision needed","why":"This attempt cannot provide it."}}'`, nil
	}})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	f.s.resync(ctx)
	var blockedReason string
	for _, item := range f.s.snapshot().Issues {
		if item.Number == 21 {
			blockedReason = item.Reason
		}
	}
	if strings.Contains(blockedReason, "#11") || !strings.Contains(blockedReason, "#13") {
		t.Errorf("blocked status %q should name only the unselected sub-issue", blockedReason)
	}
	for f.s.queueLen() > 0 {
		n := nextPriorityIssue(t, ctx, f.s)
		if err := f.reconcileQueued(ctx, n); err != nil {
			t.Fatal(err)
		}
		f.s.inflight.Wait()
	}
	close(launched)
	var order []int
	for n := range launched {
		order = append(order, n)
		doc, err := f.s.store.Load(n)
		if err != nil || !slices.ContainsFunc(doc.Ledger.Attempts, func(a ledger.Attempt) bool { return a.Role == config.RoleDesigner }) {
			t.Errorf("issue %d did not reach the designer: ledger %v, error %v", n, doc.Ledger.Attempts, err)
		}
	}
	if want := []int{10, 11, 12, 18}; !slices.Equal(order, want) {
		t.Errorf("designer launches %v, want %v", order, want)
	}
}

// A design whose PR fails CI still waits for its open blocker. In particular
// it cannot queue a fixer request that can interrupt a lower-priority holder.
func TestBlockedPriorityDesignWithFailedCIWaitsForBlocker(t *testing.T) {
	f := priorityFixture(t, "kind/design")
	f.approvedPR(write(t, "design.md"))
	f.add(githubtest.Labelled(10))
	f.edit(func(st *githubtest.State) {
		st.Issue.FieldValues = githubtest.PriorityValue("p0")
		st.Edges = map[int][]int{7: {10}}
		st.CIConclusion = "failure"
	})

	release := holdSlot(t, f.s, 8)
	defer func() { release(); f.s.inflight.Wait() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f.s.resync(ctx)
	n := nextPriorityIssue(t, ctx, f.s)
	if n != 7 {
		t.Fatalf("dequeued issue %d, want design 7", n)
	}
	if err := f.reconcileQueued(ctx, n); err != nil {
		t.Fatal(err)
	}
	for _, item := range f.s.snapshot().Issues {
		if item.Number == n {
			if item.Action != decide.ActWait.String() || !strings.Contains(item.Reason, "#10") {
				t.Errorf("design status %+v, want wait for issue 10", item)
			}
			return
		}
	}
	t.Fatal("the design has no status")
}
