package workitem

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/review"
)

type cycleGitHub struct {
	*holdtest.GitHub
	lose bool
}

var errCycleComment = errors.New("lost cycle statement response")

func (g *cycleGitHub) CreateComment(ctx context.Context, number int, body string) (int64, error) {
	if len(body) > github.TextLimit {
		return 0, fmt.Errorf("GitHub rejected a %d byte comment", len(body))
	}
	id, err := g.GitHub.CreateComment(ctx, number, body)
	comments := g.Posted[number]
	comments[len(comments)-1].URL = fmt.Sprintf("https://github.test/%d#comment-%d", number, id)
	if g.lose {
		g.lose = false
		return 0, errCycleComment
	}
	return id, err
}

func (*cycleGitHub) OpenPullRequest(_ context.Context, issue int) (int, error) {
	if issue == 2 {
		return 20, nil
	}
	return 0, nil
}

type cycleGraphGitHub struct {
	*holdtest.GitHub
	onLabels          func()
	onOpenPullRequest func()
	prReads           int
}

func (g *cycleGraphGitHub) Labels(ctx context.Context, number int) ([]string, error) {
	if hook := g.onLabels; hook != nil {
		g.onLabels = nil
		hook()
	}
	return g.GitHub.Labels(ctx, number)
}

func (g *cycleGraphGitHub) OpenPullRequest(ctx context.Context, number int) (int, error) {
	g.prReads++
	// The first read checks for a manual label. The second records which PR
	// would get the pointer when the escalation starts.
	if g.prReads == 2 && g.onOpenPullRequest != nil {
		g.onOpenPullRequest()
	}
	return g.GitHub.OpenPullRequest(ctx, number)
}

// Reject checking only before Hold's GitHub reads, testing only the pending
// flag or graph generation, or guarding only the requested phase.
func TestCycleHoldChecksGraphAtCommit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		await       bool
		publish     bool
		sameCycle   bool
		manualLabel bool
	}{
		{name: "resolved", await: true, publish: true},
		{name: "resolved in same generation", publish: true},
		{name: "pending", await: true},
		{name: "resolved with manual label", publish: true, manualLabel: true},
		{name: "same cause republished", await: true, publish: true, sameCycle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := fixtureStore(t)
			key := controlplane.IssueKey(issueNumber)
			const cause = "self-0"
			graph := map[int]controlplane.DependencyFact{issueNumber: {
				Waiting:  true,
				Selected: true,
				Raise:    cause,
				Cycle:    issues.Cycle[int]{Members: []int{issueNumber}, Edges: [][2]int{{issueNumber, issueNumber}}},
			}}
			publish := func(facts map[int]controlplane.DependencyFact) {
				t.Helper()
				if !store.ReplaceDependencies(store.DependencyGraphGeneration(), facts) {
					t.Fatal("dependency graph was refused")
				}
			}
			publish(graph)
			changed := false
			changeGraph := func() {
				changed = true
				if tc.await {
					store.AwaitDependencyGraph()
				}
				if tc.publish {
					var facts map[int]controlplane.DependencyFact
					if tc.sameCycle {
						facts = graph
					}
					publish(facts)
				}
			}
			gh := &cycleGraphGitHub{GitHub: holdtest.NewGitHub()}
			if tc.manualLabel {
				gh.IssueLabels[issueNumber] = []string{issues.ActionNeededLabel}
				gh.onLabels = changeGraph
			} else {
				gh.onOpenPullRequest = changeGraph
			}
			now := time.Now()
			service, err := decisions.New(store, gh, nil, decisions.Config{Prefix: issues.ToolPrefix, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			repo := &fakeRepository{state: "OPEN"}
			r := newReconciler(store, controlplane.NewLeases(store, controlplane.LeaseConfig{}), nil, repo, repo, fakeMaterial(true), service)
			pass := func() time.Duration {
				t.Helper()
				after, err := r.reconcile(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				now = now.Add(max(after, time.Second))
				return after
			}
			assertHold := func(want bool) {
				t.Helper()
				holds, err := decisions.ListHolds(ctx, store)
				if err != nil {
					t.Fatal(err)
				}
				if !want {
					if len(holds) != 0 || gh.LastID != 0 || gh.LabelAdds != 0 {
						t.Fatalf("unexpected holds %v, posts %d, label adds %d", holds, gh.LastID, gh.LabelAdds)
					}
					return
				}
				if len(holds) != 1 || holds[0].Cause != cause || !holds[0].Active() ||
					len(gh.Posted[issueNumber]) != 1 || !slices.Contains(gh.IssueLabels[issueNumber], issues.ActionNeededLabel) {
					t.Fatalf("cycle hold missing: holds %v, comments %v, labels %v", holds, gh.Posted, gh.IssueLabels)
				}
			}
			if after := pass(); !changed || after <= 0 {
				t.Fatalf("first pass changed graph = %t, requeue delay = %s", changed, after)
			}
			if tc.sameCycle {
				holds, err := decisions.ListHolds(ctx, store)
				if err != nil || len(holds) != 1 || holds[0].Phase != "requested" || holds[0].Cause != cause {
					t.Fatalf("republishing the same cause did not let the first pass record the hold: %v, %v", holds, err)
				}
			}
			for range 12 {
				pass()
			}
			assertHold(tc.sameCycle)
			if !tc.publish {
				publish(graph)
				for range 12 {
					pass()
				}
				assertHold(true)
			}
		})
	}
}

// Reject recording an oversized statement that can never reach the labels.
func TestLargeCycleHoldReachesLabel(t *testing.T) {
	for _, tc := range []struct {
		name    string
		members int
		degree  int
		shown   int
		want    []string
	}{
		{
			name:    "shortest cycle",
			members: 100,
			degree:  30,
			shown:   4,
			want:    []string{"#1000 is blocked by #1010", "#1010 is blocked by #1040", "#1040 is blocked by #1070", "#1070 is blocked by #1000"},
		},
		{
			name:    "first link",
			members: 3000,
			degree:  1,
			shown:   1,
			want:    []string{"#1000 is blocked by #1001, which leads back to #1000 through other open dependencies."},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			gh := &cycleGitHub{GitHub: holdtest.NewGitHub()}
			var err error
			f.decisions, err = decisions.New(f.store, gh, nil, decisions.Config{Prefix: issues.ToolPrefix, Now: func() time.Time { return f.now }})
			if err != nil {
				t.Fatal(err)
			}
			const root = 1000
			var cycle issues.Cycle[int]
			for i := range tc.members {
				cycle.Members = append(cycle.Members, root+i)
				for offset := 1; offset <= tc.degree; offset++ {
					cycle.Edges = append(cycle.Edges, [2]int{root + i, root + (i+offset)%tc.members})
				}
			}
			slices.SortFunc(cycle.Edges, func(a, b [2]int) int { return slices.Compare(a[:], b[:]) })
			f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{
				root: {Waiting: true, Raise: "large-cycle", Cycle: cycle},
			})
			for range 12 {
				after, err := f.reconcile(t.Context(), controlplane.IssueKey(root))
				if err != nil {
					t.Fatal(err)
				}
				f.now = f.now.Add(max(after, time.Second))
			}
			comments := gh.Posted[root]
			if len(comments) != 1 || !slices.Equal(gh.IssueLabels[root], []string{issues.ActionNeededLabel}) {
				t.Fatalf("comments = %d, labels = %v", len(comments), gh.IssueLabels[root])
			}
			body := comments[0].Body
			if strings.Count(body, " is blocked by ") != tc.shown {
				t.Fatalf("wrong number of links in %q", body)
			}
			rest := body
			for _, link := range tc.want {
				_, remaining, found := strings.Cut(rest, link)
				if !found {
					t.Fatalf("missing or misordered link %q in %q", link, body)
				}
				rest = remaining
			}
			for _, want := range []string{
				fmt.Sprintf("component had %d issues", tc.members),
				fmt.Sprintf("omits %d internal links", len(cycle.Edges)-tc.shown),
				"seter issue graph --repo " + f.store.Identity().Repository,
				"cycles[].members",
			} {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q in %q", want, body)
				}
			}
		})
	}
}

// Reject checkpointing escalation on the WorkItem itself, losing a partially
// written statement on restart, and abandoning the recorded PR pointer if the
// graph changes before the escalation finishes.
func TestCycleHoldsWithoutAdmittedWorkItems(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.db")
	if _, err := controlplane.Init(ctx, path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	gh := &cycleGitHub{GitHub: holdtest.NewGitHub(), lose: true}
	gh.IssueLabels[5] = []string{issues.ActionNeededLabel}
	open := func() reconciler {
		t.Helper()
		store, err := controlplane.Open(ctx, path, "o/r")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		service, err := decisions.New(store, gh, nil, decisions.Config{Prefix: issues.ToolPrefix, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		repo := &fakeRepository{state: "OPEN"}
		return newReconciler(store, controlplane.NewLeases(store, controlplane.LeaseConfig{}), nil, repo, repo, fakeMaterial(true), service)
	}
	r := open()
	graph := map[int]controlplane.DependencyFact{
		2: {Waiting: true, Raise: "cycle1-0", Cycle: issues.Cycle[int]{Members: []int{1, 2}, Edges: [][2]int{{1, 2}, {2, 1}}}},
		5: {Waiting: true, Raise: "cycle2-0", Cycle: issues.Cycle[int]{Members: []int{5}, Edges: [][2]int{{5, 5}}}},
		8: {Waiting: true, Raise: "cycle3-0", Cycle: issues.Cycle[int]{Members: []int{8, 9}, Edges: [][2]int{{8, 9}, {9, 8}}}},
	}
	r.store.ReplaceDependencies(r.store.DependencyGraphGeneration(), graph)
	pass := func(n int) error {
		after, err := r.reconcile(ctx, controlplane.IssueKey(n))
		now = now.Add(max(after, time.Second))
		return err
	}
	if err := pass(2); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12 && len(gh.Posted[2]) == 0; i++ {
		if err := pass(2); err != nil && !errors.Is(err, errCycleComment) {
			t.Fatal(err)
		}
	}
	if len(gh.Posted[2]) != 1 {
		t.Fatal("statement did not land before restart")
	}
	if err := r.store.Close(); err != nil {
		t.Fatal(err)
	}
	r = open()
	// The graph is independently derived on restart. The first component
	// has since broken, but its already recorded escalation must finish.
	r.store.ReplaceDependencies(r.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{5: graph[5], 8: graph[8]})
	for range 16 {
		for _, n := range []int{2, 5, 8} {
			if err := pass(n); err != nil {
				t.Fatal(err)
			}
		}
	}
	for n, links := range map[int][]string{2: {"#1 is blocked by #2", "#2 is blocked by #1"}, 8: {"#8 is blocked by #9", "#9 is blocked by #8"}} {
		if comments := gh.Posted[n]; len(comments) != 1 || !slices.Contains(gh.IssueLabels[n], issues.ActionNeededLabel) {
			t.Fatalf("#%d has comments %v and labels %v", n, comments, gh.IssueLabels[n])
		}
		for _, link := range links {
			if !strings.Contains(gh.Posted[n][0].Body, link) {
				t.Fatalf("statement on #%d missing %q", n, link)
			}
		}
	}
	if len(gh.Posted[20]) != 1 || !slices.Contains(gh.IssueLabels[20], issues.ActionNeededLabel) {
		t.Fatalf("PR pointer or label missing: %v, %v", gh.Posted[20], gh.IssueLabels[20])
	}
	if len(gh.Posted[5]) != 0 || gh.LabelAdds != 3 {
		t.Fatalf("manual hold was modified: comments %v, label adds %d", gh.Posted[5], gh.LabelAdds)
	}
	delete(gh.IssueLabels, 5)
	// A release of the manual hold cannot raise a new escalation from
	// the graph observed before release. Scope must publish a new cause.
	for range 12 {
		if err := pass(5); err != nil {
			t.Fatal(err)
		}
	}
	if len(gh.Posted[5]) != 0 || len(gh.IssueLabels[5]) != 0 {
		t.Fatal("manual release raised a hold from the old graph")
	}
	// Scope's next observation still finds the self-link.
	self := graph[5]
	self.Raise = "cycle2-1"
	r.store.ReplaceDependencies(r.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{5: self, 8: graph[8]})
	for range 12 {
		if err := pass(5); err != nil {
			t.Fatal(err)
		}
	}
	if len(gh.Posted[5]) != 1 || !strings.Contains(gh.Posted[5][0].Body, "#5 is blocked by #5") {
		t.Fatalf("self-link not escalated after manual release: %v", gh.Posted[5])
	}
	delete(gh.IssueLabels, 2)
	if err := pass(2); err != nil {
		t.Fatal(err)
	}
	holds, err := decisions.ListHolds(ctx, r.store)
	if err != nil || !slices.ContainsFunc(holds, func(h decisions.HoldView) bool { return h.Number == 2 && h.Active() }) {
		t.Fatalf("released while PR held: %v, %v", holds, err)
	}
	delete(gh.IssueLabels, 20)
	if err := pass(2); err != nil {
		t.Fatal(err)
	}
	holds, err = decisions.ListHolds(ctx, r.store)
	if err != nil || !slices.ContainsFunc(holds, func(h decisions.HoldView) bool { return h.Number == 2 && h.Phase == string(decisions.Released) }) {
		t.Fatalf("release was not checkpointed: %v, %v", holds, err)
	}
	if keys, err := r.store.List(ctx, controlplane.WorkItem); err != nil || len(keys) != 0 {
		t.Fatalf("escalation admitted work: %v, %v", keys, err)
	}
}

// Reject starting a cycle escalation from a graph that predates a manual
// release. The maintainer has removed the self-link as well as the label.
func TestCycleResolvedDuringManualHold(t *testing.T) {
	f := setup(t)
	gh := holdtest.NewGitHub()
	gh.IssueLabels[issueNumber] = []string{issues.ActionNeededLabel}
	var err error
	f.decisions, err = decisions.New(f.store, gh, nil, decisions.Config{Prefix: issues.ToolPrefix, Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{issueNumber: {
		Waiting: true,
		Raise:   "self-0",
		Cycle:   issues.Cycle[int]{Members: []int{issueNumber}, Edges: [][2]int{{issueNumber, issueNumber}}},
	}})
	f.pass()
	f.phase(WaitMaintainer)
	f.noGrant()

	scopeQueued := 0
	unsubscribe := f.store.Subscribe(func(key controlplane.Key) {
		if key == controlplane.ScopeKey {
			scopeQueued++
		}
	})
	defer unsubscribe()
	delete(gh.IssueLabels, issueNumber)
	// The release is visible to decisions before Scope republishes the graph.
	for range 12 {
		f.pass()
		f.now = f.now.Add(time.Minute)
	}
	f.phase(WaitBlockers)
	f.noGrant()
	if scopeQueued != 1 {
		t.Fatalf("manual release queued Scope %d times, want once", scopeQueued)
	}
	f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), nil)
	f.pass()
	f.grant(planner, 1)
	if len(gh.Posted[issueNumber]) != 0 || gh.LabelAdds != 0 {
		t.Fatalf("resolved cycle raised a new hold: %v, labels %v", gh.Posted, gh.IssueLabels)
	}
}

// Reject leasing an already advertised attempt after Scope discovers a cycle,
// and resuming an admitted item merely because its graph membership cleared.
func TestCycleBlocksAdmittedWorkUntilRelease(t *testing.T) {
	f := setup(t)
	f.store.AwaitDependencyGraph()
	f.pass()
	f.noGrant()
	f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), nil)
	f.pass() // The planner's demand predates the graph observation.
	gh := holdtest.NewGitHub()
	var err error
	f.decisions, err = decisions.New(f.store, gh, nil, decisions.Config{Prefix: issues.ToolPrefix, Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	fact := controlplane.DependencyFact{
		Waiting: true,
		Raise:   "self-0",
		Cycle:   issues.Cycle[int]{Members: []int{issueNumber}, Edges: [][2]int{{issueNumber, issueNumber}}},
	}
	f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{issueNumber: fact})
	f.noGrant()
	for range 12 {
		f.pass()
		f.now = f.now.Add(time.Minute)
	}
	if len(gh.Posted[issueNumber]) != 1 || len(gh.IssueLabels[issueNumber]) != 1 {
		t.Fatalf("hold not raised: %v, %v", gh.Posted, gh.IssueLabels)
	}
	f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), nil)
	f.pass()
	f.noGrant()
	delete(gh.IssueLabels, issueNumber)
	f.pass()
	f.pass()
	f.grant(planner, 1)
}

// Reject returning early while a dependency wait is in force, leaving a
// running author's push or result unacknowledged.
func TestDependencyWaitSettlesRunningDelivery(t *testing.T) {
	f := setup(t)
	if err := RecordPlan(t.Context(), f.store, issueNumber, Plan{Generation: 1}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	author := f.grant(implementer, 1)
	f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{issueNumber: {Waiting: true}})
	report := controlplane.SyncReport{
		Pushes: []controlplane.PushReport{{
			Generation: author.Generation,
			Push:       controlplane.Push{AttemptID: author.ID, Number: 1, Commit: deliveryHead, Replaces: author.StartHead, Kind: controlplane.PushPassing},
		}},
		Attempts: []controlplane.AttemptReport{{
			ID:         author.ID,
			Generation: author.Generation,
			Result:     harnessResult(t, implementerResult(deliverySummary, deliveryRisk)),
		}},
	}
	f.syncReport(report)
	f.pass()
	f.phase(AtWork)
	reply := f.syncReport(report)
	if len(reply.PushAcks) != 1 || !reply.PushAcks[0].Moved || f.repo.branch != deliveryHead {
		t.Fatalf("passing push not acknowledged: %+v, branch %q", reply, f.repo.branch)
	}
	f.pass()
	f.deliveryState(author.ID, measures.StateSettled, measures.OutcomeDone)
	if reply := f.syncReport(report); !slices.Equal(reply.Acknowledged, []string{author.ID}) {
		t.Fatalf("result not acknowledged: %+v", reply)
	}
	if len(f.repo.prs) != 1 || f.repo.prs[0].HeadOID != deliveryHead {
		t.Fatalf("delivery not published: %+v", f.repo.prs)
	}
	if err := RecordReview(t.Context(), f.store, issueNumber, Review{Generation: 2, Head: deliveryHead, Verdict: review.Changes}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.phase(WaitBlockers)
	f.noGrant()
	f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), nil)
	f.pass()
	f.phase(ToFix)
	f.grant(implementer, 2)
}

// Reject a cycle hold masking closure and retaining the runner's directory.
func TestClosedIssueWithCycleHoldReleasesWorkItem(t *testing.T) {
	f := setup(t)
	gh := holdtest.NewGitHub()
	var err error
	f.decisions, err = decisions.New(f.store, gh, nil, decisions.Config{Prefix: issues.ToolPrefix, Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{issueNumber: {
		Waiting: true,
		Raise:   "self-0",
		Cycle:   issues.Cycle[int]{Members: []int{issueNumber}, Edges: [][2]int{{issueNumber, issueNumber}}},
	}})
	for range 12 {
		f.pass()
		f.now = f.now.Add(time.Minute)
	}
	f.phase(WaitMaintainer)
	f.repo.state = "CLOSED"
	f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
	f.pass()
	f.phase(Done)
	reply := f.syncReport(controlplane.SyncReport{WorkItems: []string{f.key.ID}})
	if !slices.Equal(reply.Released, []string{f.key.ID}) || !slices.Equal(gh.IssueLabels[issueNumber], []string{issues.ActionNeededLabel}) {
		t.Fatalf("released directories = %v, hold labels = %v", reply.Released, gh.IssueLabels[issueNumber])
	}
}

// Reject allowing an approved head to advance toward a new enqueue while
// it has open blockers, even with settled nits and passing checks.
func TestDependencyWaitBlocksMergeReadiness(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	f.approveCIHead()
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "success"}}
	f.pass()
	_, item := f.phase(MakeNits)
	facts := f.ciFacts(item)
	facts.NitsSettled = true
	if pr, _ := readyHead(facts); pr != 24 {
		t.Fatalf("fixture head not ready: %+v", facts)
	}
	f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{issueNumber: {Waiting: true}})
	f.pass()
	f.phase(WaitBlockers)
	cfg, _, _ := f.store.Target()
	waiting, err := f.observe(t.Context(), f.key, item, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	waiting.ChecksPassed, waiting.NitsSettled = true, true
	if pr, _ := readyHead(waiting); pr != 0 {
		t.Fatal("phase allowed waiting head to merge")
	}
	if pr, head, err := f.mergeReady(t.Context(), f.key); err != nil || pr != 0 || head != "" {
		t.Fatalf("merge readiness = %d %q, %v", pr, head, err)
	}
}

// Reject advertising implementer demand through rules 3 or 4 while the
// dependency graph reports an open local blocker.
func TestDependencyWaitAfterTerminalPR(t *testing.T) {
	for _, state := range []string{"CLOSED", "MERGED"} {
		t.Run(state, func(t *testing.T) {
			f := setup(t)
			f.repo.prs = []github.PR{{Number: 42, State: state, HeadOID: deliveryHead}}
			if state == "MERGED" {
				// The previously completed issue has been reopened.
				if _, err := f.recordIssueClosed(t.Context(), f.key, 42); err != nil {
					t.Fatal(err)
				}
			}
			f.pass()
			if _, item := f.phase(Ready); item.NextRole != implementer {
				t.Fatalf("initial demand = %q, want implementer", item.NextRole)
			}
			f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{issueNumber: {Waiting: true}})
			f.pass()
			if _, item := f.phase(WaitBlockers); item.NextRole != "" {
				t.Fatalf("waiting item advertised %q", item.NextRole)
			}

			// Publish the next resync's observation of a closed blocker.
			// Without reconciling again, check that no stale demand remains.
			// The lease guard cannot mask unwithdrawn demand on a clear graph.
			f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), nil)
			f.noGrant()
			f.pass()
			if _, item := f.phase(Ready); item.NextRole != implementer {
				t.Fatalf("resumed demand = %q, want implementer", item.NextRole)
			}
			f.grant(implementer, 1)
		})
	}
}

// Reject resetting a fix's session deadline when either controller encounters
// pending resyncs that complete without finding a blocker.
func TestDependencyResyncPreservesFixSessionWait(t *testing.T) {
	f := setup(t, ciConfig)
	f.openCIHead()
	ctx := t.Context()
	author, err := f.store.GrantAttempt(ctx, controlplane.Grant{
		WorkItem: f.key.ID,
		Role:     implementer,
		Profile:  "fixture/write/medium",
		Runner:   "offline",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, applied, err := f.store.EndAttempt(ctx, author.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone, Session: "old-session"}); err != nil || !applied {
		t.Fatalf("end author: %t, %v", applied, err)
	}
	if _, err := f.store.SettleApplied(ctx, author.ID); err != nil {
		t.Fatal(err)
	}
	f.repo.checkRuns = []github.MergeCheckRun{{ID: 1, Name: "CI", AppSlug: "github-actions", Conclusion: "failure"}}
	f.pass()
	f.phase(ToFix)
	f.noGrant()

	cfg, _, _ := f.store.Target()
	deadline := f.now.Add(cfg.Work.SessionWait.Other.Duration)
	for pass := 0; f.now.Before(deadline); pass++ {
		f.now = f.now.Add(time.Minute)
		f.store.AwaitDependencyGraph()
		if pass%2 == 0 {
			f.pass()
			f.phase(WaitBlockers)
		} else {
			f.noGrant()
		}
		f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), nil)
		// Even after the deadline, the suspended job needs a fresh Want.
		f.noGrant()
		f.pass()
		f.phase(ToFix)
		if f.now.Before(deadline) {
			f.noGrant()
		}
	}
	if grant := f.grant(implementer, 2); grant.Resume != "" {
		t.Fatalf("fallback grant included the offline runner's session: %+v", grant)
	}
}
