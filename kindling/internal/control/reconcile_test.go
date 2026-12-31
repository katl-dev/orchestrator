package control

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/backlog"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

type mergeObservationGitHub struct {
	githubtest.GitHub
	onRequest func(*http.Request)
}

func (g mergeObservationGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	// The hook may block or run another pass before the fake locks its state.
	g.onRequest(r)
	return g.GitHub.RoundTrip(r)
}

func setMergeObservationHook(f *fixture, hook func(*http.Request)) {
	f.t.Helper()
	transport := mergeObservationGitHub{
		GitHub:    githubtest.GitHub{File: f.file, Origin: f.repo.Origin},
		onRequest: hook,
	}
	f.transport.use(transport)
}

const (
	firstMerge = "PUT pulls/70/merge"
	staleMerge = "PUT pulls/60/merge"
)

func prepareMergePair(f *fixture) (firstHead, peerHead string) {
	f.t.Helper()
	firstHead = f.approvedPR(func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, "first.go"), []byte("package first\n"), 0o644); err != nil {
			f.t.Fatal(err)
		}
	})
	peerHead = f.repo.Commit(issue.BranchName(6), map[string]string{"other/second.go": "package other\n"}, "second change")
	peer := githubtest.OpenPR(peerHead, false)
	peer.Number, peer.Base.Ref, peer.Head.Ref = 60, "main", issue.BranchName(6)
	ghIssue := decidetest.OpenIssue()
	ghIssue.Number, ghIssue.User.Login = 6, "a"
	f.edit(func(st *githubtest.State) {
		st.PR.Base.Ref = "main"
		st.Others = map[int]githubtest.OtherIssue{6: {Issue: ghIssue}}
		st.OtherPRs = []github.PR{*peer}
	})
	if err := f.s.store.Edit(6, func(d *issue.Document) {
		d.EditPR(peer.Number, func(p *issue.PullRequestRecords) {
			p.Reviews = append(p.Reviews, issue.DisplayRecord[issue.Review]{Value: issue.Review{Head: peerHead, Verdict: ledger.OutcomeApprove}})
		})
	}); err != nil {
		f.t.Fatal(err)
	}
	return firstHead, peerHead
}

// Reject merging from an observation during which another merge completed,
// including when that merge's response was lost.
func TestReconcileReobservesAfterInterveningMerge(t *testing.T) {
	for _, tc := range []struct {
		name string
		lost bool
	}{
		{name: "merge succeeded"},
		{name: "merge response lost", lost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			s := f.s
			mergedHead, staleHead := prepareMergePair(f)
			if tc.lost {
				f.edit(func(st *githubtest.State) { st.FailOn, st.Lost = firstMerge, true })
			}
			ctx := t.Context()
			merge := sync.OnceFunc(func() {
				// The other pass has already read that its head is up to date.
				err := s.reconcile(ctx, 7)
				if tc.lost {
					if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
						t.Fatalf("merge with lost response returned %v, want HTTP 500", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			})
			setMergeObservationHook(f, func(r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/actions/runs" && r.URL.Query().Get("head_sha") == staleHead {
					merge()
				}
			})

			if err := s.reconcile(ctx, 6); err != nil {
				t.Fatal(err)
			}
			st := f.state()
			if st.MergedSHA != mergedHead || slices.Contains(st.Writes, staleMerge) {
				t.Fatalf("wanted only the intervening merge to land, got merged head %q and writes %v", st.MergedSHA, st.Writes)
			}
			if !s.queued(6) ||
				!strings.Contains(shown(s, 6).Reason, "default branch moved") {
				t.Fatalf("stale pass did not wait and requeue, status %+v", shown(s, 6))
			}

			f.edit(func(st *githubtest.State) { st.BehindHeads = map[string]int{staleHead: 1} })
			if err := s.reconcile(ctx, 6); err != nil {
				t.Fatal(err)
			}
			if st := f.state(); slices.Contains(st.Writes, staleMerge) {
				t.Fatalf("the fresh pass merged a head behind the default branch: %v", st.Writes)
			}
		})
	}
}

type dependencyObservationGitHub struct {
	githubtest.GitHub
	method, path    string
	afterDependency func()
}

func (g *dependencyObservationGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := g.GitHub.RoundTrip(r)
	if g.afterDependency != nil && r.Method == g.method && r.URL.Path == g.path {
		after := g.afterDependency
		g.afterDependency = nil // Filing can read the same routes.
		after()
	}
	return resp, err
}

func newDependencyObservationFixture(t *testing.T, task, blocked int, method, path string, lost bool) *fixture {
	t.Helper()
	f := newFiling(t, "kind/design")
	s := f.s
	a := decidetest.DesignDone("h1")
	mergedDesign(f, a)
	ready := decidetest.OpenIssue("kindling", issue.LabelTask)
	ready.Number, ready.Title = task, "Waiting issue"
	f.add(ready)
	if blocked != task {
		f.addEpic(blocked)
	}
	d := filingtest.LeaseDraft()
	d.Blocks = []int{blocked}
	f.postDrafts(a.Started, d)
	if lost {
		f.edit(func(st *githubtest.State) {
			st.FailOn, st.Lost = fmt.Sprintf("POST issues/%d/dependencies/blocked_by", blocked), true
		})
	}

	transport := &dependencyObservationGitHub{
		GitHub: githubtest.GitHub{File: f.file, Origin: f.repo.Origin},
		method: method,
		path:   path,
		afterDependency: func() {
			err := s.reconcile(t.Context(), 7)
			if lost {
				if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
					t.Fatalf("filing with lost response returned %v, want HTTP 500", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		},
	}
	f.transport.use(transport)
	return f
}

// Reject admitting work from an old dependency read, tracking changes only
// against the directly blocked issue, ignoring writes with lost responses, or
// keeping a slot claim once the fresh pass finds the issue blocked.
func TestReconcileReobservesAfterInterveningDependencyLink(t *testing.T) {
	const task = 50
	for _, tc := range []struct {
		name         string
		blocked      int
		method, path string
		lost         bool
	}{
		{name: "direct link", blocked: task, method: http.MethodGet, path: "/repos/o/r/issues/50"},
		{name: "inherited link", blocked: 30, method: http.MethodPost, path: "/graphql"},
		{name: "lost response", blocked: task, method: http.MethodGet, path: "/repos/o/r/issues/50", lost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDependencyObservationFixture(t, task, tc.blocked, tc.method, tc.path, tc.lost)
			s := f.s
			s.setSlots(1)
			s.sched.Start(task, false)
			s.sched.End(task, true) // a job has just ended, so the task contends for a slot
			if tc.blocked != task {
				f.edit(func(st *githubtest.State) { st.Parents = map[int]int{task: tc.blocked} })
			}
			ctx := t.Context()
			if err := s.reconcile(ctx, task); err != nil {
				t.Fatal(err)
			}
			made, edges := f.created(), f.state().Edges[tc.blocked]
			if len(made) != 1 || made[0].State != "open" || !slices.Equal(edges, []int{made[0].Number}) {
				t.Fatalf("wanted one open draft blocking #%d, got drafts %v and blockers %v", tc.blocked, made, edges)
			}
			doc, err := s.store.Load(task)
			if err != nil {
				t.Fatal(err)
			}
			queued := s.queued(task)
			if !queued || s.waitsForSlot(task) || s.running[task] != nil || len(doc.Ledger.Attempts) != 0 {
				t.Fatalf("stale pass left queued=%t, slot wait=%t, job=%v, attempts=%d", queued, s.waitsForSlot(task), s.running[task], len(doc.Ledger.Attempts))
			}
			if status, shown := s.statuses.Of(task); shown {
				t.Fatalf("stale pass published status %+v", status)
			}

			if err := s.reconcile(ctx, task); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("blocked by #%d", made[0].Number)
			if status := shown(s, task); status.Reason != want || s.waitsForSlot(task) {
				t.Fatalf("fresh pass has status %+v, waiting=%t, want %q and no claim", status, s.waitsForSlot(task), want)
			}
			finish := make(chan struct{})
			defer close(finish)
			if !ask(t, s, task+1, finish) {
				t.Error("the slot is still kept for the blocked task")
			}
		})
	}
}

// Reject dropping either kind of claim on a repeat or creating a claim for
// an issue that had none.
func TestReconcileKeepsSlotClaimAfterInterveningDependencyLink(t *testing.T) {
	const task, waiter, unrelated = 50, 60, 30
	for _, tc := range []struct {
		name               string
		returning, waiting bool
	}{
		{name: "returning", returning: true},
		{name: "waiting", waiting: true},
		{name: "no claim"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDependencyObservationFixture(t, task, unrelated, http.MethodGet, "/repos/o/r/issues/50", false)
			s := f.s
			s.rankBy(map[int]backlog.Key{
				task:   {Number: task, Progress: backlog.NeedsPlan},
				waiter: {Number: waiter, Progress: backlog.NeedsPlan},
			})
			s.setSlots(0)
			s.sched.Start(waiter, true)
			if tc.returning {
				s.sched.Start(task, false)
				s.sched.End(task, true)
			}
			if tc.waiting {
				s.sched.Start(task, true)
			}
			s.setSlots(1)

			if err := s.reconcile(t.Context(), task); err != nil {
				t.Fatal(err)
			}
			if queued, running := s.queued(task), s.jobRunning(task); !queued || running {
				t.Fatalf("stale pass left task queued=%t, job running=%t", queued, running)
			}
			if status, shown := s.statuses.Of(task); shown {
				t.Fatalf("stale pass published status %+v", status)
			}

			// The lower-ranked waiter can ask before the task's repeat runs.
			finish := make(chan struct{})
			defer close(finish)
			wantWaiter := !tc.returning && !tc.waiting
			if started := ask(t, s, waiter, finish); started != wantWaiter {
				t.Fatalf("lower-ranked waiter started=%t, want %t", started, wantWaiter)
			}
			if !wantWaiter && !ask(t, s, task, finish) {
				t.Fatal("task did not take the slot it kept through the repeat")
			}
		})
	}
}

// Reject a missing step lock or a lock that covers the merge write but
// leaves its stale-observation check outside.
func TestReconcileSerializesDirectMergeDecisions(t *testing.T) {
	f := newSerialFixture(t)
	s := f.s
	mergedHead, _ := prepareMergePair(f)
	mergeStarted, release := make(chan struct{}), make(chan struct{})
	releaseMerge := sync.OnceFunc(func() { close(release) })
	setMergeObservationHook(f, func(r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Path == "/repos/o/r/pulls/70/merge" {
			close(mergeStarted)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	})

	const timeout = 20 * time.Second
	deadline := time.Now().Add(timeout)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	type pass struct {
		issue  int
		done   <-chan struct{}
		result <-chan error
	}
	var passes []pass
	t.Cleanup(func() {
		releaseMerge()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for _, p := range passes {
			select {
			case <-p.done:
			case <-timer.C:
				t.Fatalf("issue %d did not finish during cleanup", p.issue)
			}
		}
	})
	startPass := func(n int) pass {
		done, result := make(chan struct{}), make(chan error, 1)
		p := pass{issue: n, done: done, result: result}
		passes = append(passes, p)
		go func() {
			defer close(done)
			result <- s.reconcile(ctx, n)
		}()
		return p
	}

	// Start PR 70 first so that the older PR 60 cannot get ahead in the merge lane.
	first := startPass(7)
	select {
	case <-mergeStarted:
	case err := <-first.result:
		t.Fatalf("issue 7 returned %v before requesting a merge", err)
	case <-ctx.Done():
		t.Fatal("issue 7 did not reach its merge request")
	}
	peer := startPass(6)
	// PR 70 is parked in the transport. Only recognize a reconcile waiting on a mutex.
	waitForGoroutine(t, peer.done, deadline, "(*Kindling).reconcile(", "[sync.Mutex.Lock]")
	releaseMerge()
	for _, p := range passes {
		select {
		case err := <-p.result:
			if err != nil {
				t.Fatalf("issue %d returned %v", p.issue, err)
			}
		case <-ctx.Done():
			t.Fatalf("issue %d did not finish reconciling", p.issue)
		}
	}

	st := f.state()
	if slices.Contains(st.Writes, staleMerge) {
		t.Fatalf("PR 60 requested a merge from a stale observation, writes %v", st.Writes)
	}
	if st.MergedSHA != mergedHead {
		t.Fatalf("merged head %q, want %q for PR 70", st.MergedSHA, mergedHead)
	}
	if !strings.Contains(shown(s, 6).Reason, "default branch moved") ||
		!s.queued(6) {
		t.Fatalf("issue 6 did not wait and requeue, status %+v", shown(s, 6))
	}
}
