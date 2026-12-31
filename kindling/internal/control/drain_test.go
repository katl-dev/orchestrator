package control

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/api"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

type drainGitHub struct {
	githubtest.GitHub
	readIssue   func(string)
	holdRequest func(*http.Request) bool
}

func (g drainGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if g.holdRequest != nil && g.holdRequest(r) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	if g.readIssue != nil && r.Method == http.MethodGet && path.Dir(r.URL.Path) == "/repos/o/r/issues" {
		g.readIssue(path.Base(r.URL.Path))
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
	}
	return g.GitHub.RoundTrip(r)
}

// A manual resync must outlive its HTTP response and end with the service's
// work context. Waiting on an actual request also rejects a skipped resync.
func TestDrainCancelsAPIResync(t *testing.T) {
	f := newSerialFixture(t)
	runtime, err := os.MkdirTemp("", "kindling-api-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtime) })
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	f.drainWork()
	started := make(chan context.Context, 1)
	f.transport.use(drainGitHub{
		GitHub: f.fake(),
		holdRequest: func(r *http.Request) bool {
			if r.URL.Path != "/graphql" {
				return false
			}
			started <- r.Context()
			return true
		},
	})
	srv, err := api.Serve(f.s.config().StateDir, f.s.apiBackend(f.workContext()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()
	dialer := new(net.Dialer)
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", status.SocketPath(f.s.config().StateDir))
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Post("http://kindling/resync", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("resync status = %s, want accepted", resp.Status)
	}
	select {
	case request := <-started:
		if err := request.Err(); err != nil {
			t.Fatalf("the API response cancelled resync: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resync never requested the issue graph")
	}
	f.s.Stop()
	done := make(chan struct{})
	go func() { f.s.inflight.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("resync request survived the drain")
	}
}

// Reject retrying or reporting a failed service start when the operator stops
// during its first GitHub request.
func TestDrainDuringStartupReturnsCleanly(t *testing.T) {
	f := newSerialFixture(t)
	if err := f.s.store.Close(); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	f.transport.use(drainGitHub{
		GitHub: f.fake(),
		holdRequest: func(r *http.Request) bool {
			if r.URL.Path != "/app" {
				return false
			}
			close(started)
			return true
		},
	})
	done := make(chan error, 1)
	go func() { done <- f.s.Run(t.Context()) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("Run returned before its first request: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("startup did not make its first GitHub request")
	}
	f.s.Stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startup request survived the drain")
	}
}

// A cancelled cat-file can look like a missing build. The pass must leave a
// suspended attempt alone when the rebuild observation ignores that error.
func TestDrainLeavesSuspendedWorkOnCancelledRead(t *testing.T) {
	f := newSerialFixture(t, issue.LabelTask)
	f.s.config().Self.Sources = []string{"kindling/"}
	f.s.setBuildCommit(f.repo.Run(f.repo.Origin, "rev-parse", "main"))
	f.add(github.Issue{Number: 41, State: "closed"})
	f.seed(func(d *issue.Document) {
		d.CompleteAttempt(7, ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Started: time.Now(), Blockers: []int{41}})
	})
	f.seed(func(d *issue.Document) {
		d.Suspended = &issue.SuspendedJob{
			Kind: "implement",
			Attempts: []issue.SuspendedAttempt{
				{Attempt: ledger.Attempt{Started: time.Now(), Role: config.RoleImplementer, Cost: 1}},
			},
		}
	})
	before := f.document()

	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	gate := t.TempDir()
	const script = `#!/bin/sh
for arg do
	if [ "$arg" = cat-file ]; then
		: > "$KINDLING_TEST_READ_GATE/ready" || exit $?
		exec sleep 30
	fi
done
exec "$KINDLING_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(gate, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KINDLING_TEST_GIT", git)
	t.Setenv("KINDLING_TEST_READ_GATE", gate)
	t.Setenv("PATH", gate+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.drainWork()
	done := make(chan error, 1)
	go func() { done <- f.reconcile() }()
	waitSwitchMarker(t, gate, "ready")
	f.s.Stop()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("cancelled observation = %v, want cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cat-file survived the drain")
	}
	got := f.document()
	if !reflect.DeepEqual(got.Suspended, before.Suspended) || !reflect.DeepEqual(got.Ledger, before.Ledger) {
		t.Fatal("cancelled observation changed the suspended attempt or ledger")
	}
}

// Reject taking queued issues after a drain or completing a pass already in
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
			ctx, cancel := s.workContext(t.Context())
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
					<-ctx.Done()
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
			s.revisit.List(7, github.Issue{}, nil, nil)
			if !tc.drainOnRead {
				s.Drain()
			}
			s.reconcileQueue(ctx)

			if ctx.Err() == nil {
				t.Fatal("drain left the reconcile context live")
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
				// A pass can take an issue before the drain and stop before its read.
				if (!tc.drainOnRead || n >= 7+maxPasses) && !queued {
					t.Errorf("issue #%d left the queue after reading %v", n, reads)
				}
			}
			if tc.drainOnRead && s.revisit.Seen(7) {
				t.Error("the cancelled pass was recorded as finished")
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
	s.revisit.List(7, github.Issue{}, nil, nil)
	synctest.Test(t, func(t *testing.T) {
		s.resetScheduler()
		s.sched.Add(7)
		reads := make(chan string, 2)
		work, cancel := s.workContext(t.Context())
		defer cancel()
		transport := drainGitHub{
			GitHub: githubtest.GitHub{File: f.file, Origin: f.repo.Origin},
			readIssue: func(n string) {
				reads <- n
				<-work.Done()
			},
		}
		f.transport.use(transport)
		done := make(chan struct{})
		go func() {
			s.reconcileQueue(work)
			close(done)
		}()

		synctest.Wait()
		if got := len(reads); got != 1 {
			t.Fatalf("%d blocked issue reads, want 1", got)
		}
		s.sched.Add(7)
		s.Drain()
		synctest.Wait()

		select {
		case <-done:
		default:
			t.Error("dispatcher stayed blocked after drain")
		}
		if work.Err() == nil {
			t.Error("the reconcile loop's context stayed live")
		}
		if got := len(reads); got != 1 {
			t.Errorf("%d issue reads, want 1", got)
		} else if n := <-reads; n != "7" {
			t.Errorf("read issue #%s, want #7", n)
		}
		if !s.queued(7) {
			t.Error("requeued issue #7 did not stay pending")
		}
		if s.revisit.Seen(7) {
			t.Error("the cancelled pass was recorded as finished")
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
	for n := 7; n < 7+count; n++ {
		s.revisit.List(n, github.Issue{}, nil, nil)
	}
	synctest.Test(t, func(t *testing.T) {
		s.resetScheduler()
		for n := 7; n < 7+count; n++ {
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
			s.reconcileQueue(loop)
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
		for n := 7; n < 7+count; n++ {
			if !s.revisit.Seen(n) {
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

// Reject leaving ordinary work alive, admitting another job, or requeueing.
func TestDrainCancelsRunningJobAndStartsNoMore(t *testing.T) {
	s := drainFixture()
	ctx, cancel := s.workContext(t.Context())
	defer cancel()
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
	s.Drain() // repeating changes nothing

	secondRan := false
	startJob(t, s, ctx, 2, func(context.Context, *attempt.Job) error { secondRan = true; return nil })
	if !s.snapshot().Draining {
		t.Fatal("service is not draining")
	}

	result := make(chan error, 1)
	go func() { result <- s.finish(jobs.HardContext(ctx)) }()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("finish did not return after the job ended")
	}
	if err := <-stopped; err != context.Canceled {
		t.Errorf("job ended with %v, want cancellation", err)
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

// The hard stop must reach the real agent child even after the drain has
// cancelled the job context and left that child running.
func TestHardStopCancelsTurnAfterDrain(t *testing.T) {
	f, h := switchAuthorFixture(t, []string{replanDelivery}, holdChild)
	h.unfinished = []int{0}
	hard, stop := context.WithCancel(t.Context())
	defer stop()
	work, cancel := f.s.workContext(hard)
	defer cancel()
	if err := f.s.reconcile(work, 7); err != nil {
		t.Fatal(err)
	}
	dir := f.s.ws.IssueWorktree(7)
	waitSwitchMarker(t, dir, "ready")
	f.s.Stop()
	done := make(chan struct{})
	go func() { f.s.inflight.Wait(); close(done) }()
	select {
	case <-done:
		t.Fatal("the first signal stopped the turn")
	case <-time.After(50 * time.Millisecond):
	}
	stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		releaseSwitchChild(t, dir)
		t.Fatal("the hard stop did not cancel the turn")
	}
	doc := f.document()
	a := doc.Ledger.Attempts[len(doc.Ledger.Attempts)-1]
	if len(h.specs) != 1 || doc.Suspended != nil || a.Role != config.RoleImplementer || !a.OperatorStopped() {
		t.Fatalf("hard stop left a suspended turn or failed to record the stop: %+v", a)
	}
}
