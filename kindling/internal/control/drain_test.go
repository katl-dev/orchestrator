package control

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"path"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

type drainGitHub struct {
	githubtest.GitHub
	readIssue func(string)
}

func (g drainGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet && path.Dir(r.URL.Path) == "/repos/o/r/issues" {
		g.readIssue(path.Base(r.URL.Path))
	}
	return g.GitHub.RoundTrip(r)
}

// Reject taking queued issues after a drain or cancelling a pass already in
// hand when the drain begins.
func TestDrainStopsTakingQueuedIssues(t *testing.T) {
	for _, tc := range []struct {
		name        string
		drainOnRead bool
	}{
		{name: "before the first pass"},
		{name: "during the first pass", drainOnRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			s := f.s
			ctx := t.Context()
			loop, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			var mu sync.Mutex
			var reads []string
			transport := drainGitHub{
				GitHub: githubtest.GitHub{File: f.file, Origin: f.repo.Origin},
				readIssue: func(n string) {
					mu.Lock()
					reads = append(reads, n)
					mu.Unlock()
					if n == "7" {
						s.Drain()
					}
					select {
					case <-s.life.drained:
					case <-loop.Done():
					}
				},
			}
			f.transport.use(transport)

			const backlog = 100
			f.edit(func(st *githubtest.State) {
				st.Others = map[int]githubtest.OtherIssue{}
				for n := 8; n < 7+maxPasses; n++ {
					i := decidetest.OpenIssue()
					i.Number = n
					st.Others[n] = githubtest.OtherIssue{Issue: i}
				}
			})
			for n := 7; n < 7+backlog; n++ {
				s.sched.Add(n)
			}
			s.poll.selected = map[int]bool{}
			s.listed = map[int]string{7: "first pass"}
			if !tc.drainOnRead {
				s.Drain()
			}
			s.reconcileQueue(loop, ctx)

			if loop.Err() != nil {
				t.Fatal("the reconcile loop waited for its deadline after the drain")
			}
			if tc.drainOnRead {
				if !slices.Contains(reads, "7") || len(reads) > maxPasses {
					t.Fatalf("read issues %v, want #7 and at most %d reads", reads, maxPasses)
				}
			} else if len(reads) != 0 {
				t.Fatalf("read issues %v after draining before the first pass", reads)
			}
			for n := 7; n < 7+backlog; n++ {
				queued := s.queued(n)
				if queued == slices.Contains(reads, strconv.Itoa(n)) {
					t.Errorf("issue #%d queued = %t after reading %v", n, queued, reads)
				}
			}
			if tc.drainOnRead && s.seen[7] != s.listed[7] {
				t.Error("the first pass did not finish")
			}
		})
	}
}

// Reject handing out a requeued issue after drain, dropping it after dequeue,
// or waiting for loop cancellation to stop the dispatcher.
func TestDrainKeepsRequeuedIssuePending(t *testing.T) {
	f := newFixture(t)
	s := f.s
	s.poll.selected = map[int]bool{}
	s.listed = map[int]string{7: "first pass"}
	synctest.Test(t, func(t *testing.T) {
		s.resetScheduler()
		s.sched.Add(7)
		reads := make(chan string, 2)
		hold, release := context.WithCancel(t.Context())
		defer release()
		transport := drainGitHub{
			GitHub: githubtest.GitHub{File: f.file, Origin: f.repo.Origin},
			readIssue: func(n string) {
				reads <- n
				<-hold.Done()
			},
		}
		f.transport.use(transport)
		loop, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			s.reconcileQueue(loop, t.Context())
			close(done)
		}()

		synctest.Wait()
		if got := len(reads); got != 1 {
			t.Fatalf("%d blocked issue reads, want 1", got)
		}
		s.sched.Add(7)
		s.Drain()
		release()
		synctest.Wait()

		select {
		case <-done:
		default:
			t.Error("dispatcher stayed blocked after drain")
		}
		if loop.Err() != nil {
			t.Error("the reconcile loop's context was cancelled")
		}
		if got := len(reads); got != 1 {
			t.Errorf("%d issue reads, want 1", got)
		} else if n := <-reads; n != "7" {
			t.Errorf("read issue #%s, want #7", n)
		}
		if !s.queued(7) {
			t.Error("requeued issue #7 did not stay pending")
		}
		if s.seen[7] != s.listed[7] {
			t.Error("the first pass did not finish")
		}
	})
}

// Reject both a serial dispatcher and one that starts more than maxPasses
// observations while the issue reads are blocked.
func TestReconcileQueueBoundsConcurrentObservations(t *testing.T) {
	f := newFixture(t)
	s := f.s
	const count = maxPasses + 2
	f.edit(func(st *githubtest.State) {
		st.Others = map[int]githubtest.OtherIssue{}
		for n := 8; n < 7+count; n++ {
			i := decidetest.OpenIssue()
			i.Number = n
			st.Others[n] = githubtest.OtherIssue{Issue: i}
		}
	})
	s.poll.selected = map[int]bool{}
	s.listed = map[int]string{}
	for n := 7; n < 7+count; n++ {
		s.listed[n] = strconv.Itoa(n)
	}
	synctest.Test(t, func(t *testing.T) {
		s.resetScheduler()
		for n := range s.listed {
			s.sched.Add(n)
		}
		reads := make(chan string, count)
		release := make(chan struct{})
		transport := drainGitHub{
			GitHub: githubtest.GitHub{File: f.file, Origin: f.repo.Origin},
			readIssue: func(n string) {
				reads <- n
				<-release
			},
		}
		f.transport.use(transport)
		loop, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			s.reconcileQueue(loop, t.Context())
			close(done)
		}()

		synctest.Wait()
		if got := len(reads); got != maxPasses {
			t.Errorf("%d blocked issue reads, want %d", got, maxPasses)
		}
		close(release)
		synctest.Wait()
		cancel()
		<-done
		if len(reads) != count || !s.sched.Snapshot().Idle() {
			t.Errorf("%d issue reads, idle = %t after release, want %d and idle", len(reads), s.sched.Snapshot().Idle(), count)
		}
		for n, fp := range s.listed {
			if s.seen[n] != fp {
				t.Errorf("issue #%d did not finish", n)
			}
		}
	})
}

func drainFixture() *Kindling {
	return New(&config.Config{Slots: 2}, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func startJob(t *testing.T, s *Kindling, ctx context.Context, n int, run func(context.Context, *attempt.Job) error) {
	t.Helper()
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: n}}}}
	if err := s.start(ctx, o, decide.Action{Kind: decide.ActPlan}, "plan", run); err != nil {
		t.Fatal(err)
	}
}

// A drain that cancelled running jobs, started the next one, or requeued the
// finished one would each fail here: the job's closing write must happen, the
// second job must never run, and nothing may wait in the queue afterwards.
func TestDrainLetsRunningJobFinishAndStartsNoMore(t *testing.T) {
	s := drainFixture()
	ctx := context.Background()
	release := make(chan struct{})
	started := make(chan struct{})
	wrote := false
	startJob(t, s, ctx, 1, func(ctx context.Context, j *attempt.Job) error {
		close(started)
		<-release
		if ctx.Err() != nil {
			t.Error("drain cancelled the running job's context")
		}
		wrote = true // stands for the push, the pull request and the ledger
		return nil
	})
	<-started

	s.Drain()
	s.Drain() // repeating changes nothing

	secondRan := false
	startJob(t, s, ctx, 2, func(context.Context, *attempt.Job) error { secondRan = true; return nil })
	if !s.snapshot().Draining || len(s.running) != 1 {
		t.Fatalf("draining %v, running %d: want draining with only the first job", s.snapshot().Draining, len(s.running))
	}

	result := make(chan error, 1)
	go func() { result <- s.finish(ctx) }()
	select {
	case err := <-result:
		t.Fatalf("finish returned (%v) while a job was still running", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finish did not return after the job ended")
	}
	if !wrote {
		t.Error("the job did not run to completion")
	}
	if secondRan {
		t.Error("a job started after the drain")
	}
	if n := s.queueLen(); n != 0 {
		t.Errorf("%d issues queued after the drain; a finished job must not be requeued", n)
	}
}

// Without the hard stop reaching jobs, the second signal would wait for them.
func TestHardStopCancelsRunningJobAndReturnsPromptly(t *testing.T) {
	s := drainFixture()
	ctx, kill := context.WithCancel(context.Background())
	started := make(chan struct{})
	stopped := make(chan error, 1)
	startJob(t, s, ctx, 1, func(ctx context.Context, j *attempt.Job) error {
		close(started)
		<-ctx.Done()
		stopped <- ctx.Err()
		return ctx.Err()
	})
	<-started

	s.Drain()
	kill()

	result := make(chan error, 1)
	go func() { result <- s.finish(ctx) }()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("finish did not return promptly after the hard stop")
	}
	if err := <-stopped; err == nil {
		t.Error("the job was not cancelled")
	}
}
