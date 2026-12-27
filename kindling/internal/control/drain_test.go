package control

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"path"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type drainGitHub struct {
	fakeGitHub
	readIssue func(string)
}

func (g drainGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet && path.Dir(r.URL.Path) == "/repos/o/r/issues" {
		g.readIssue(path.Base(r.URL.Path))
	}
	return g.fakeGitHub.RoundTrip(r)
}

// Reject taking queued issues after a drain or cancelling a pass already in
// hand when the drain begins.
func TestDrainStopsTakingQueuedIssues(t *testing.T) {
	for _, tc := range []struct {
		name        string
		drainOnRead bool
		wantReads   []string
	}{
		{name: "before the first pass"},
		{name: "during the first pass", drainOnRead: true, wantReads: []string{"7"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			s := f.s
			ctx := t.Context()
			loop, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			var reads []string
			transport := drainGitHub{
				fakeGitHub: fakeGitHub{file: f.file, origin: f.repo.origin},
				readIssue: func(n string) {
					reads = append(reads, n)
					s.Drain()
				},
			}
			gh, err := github.New("o/r", testApp(t), transport, nil)
			if err != nil {
				t.Fatal(err)
			}
			s.gh = gh

			const backlog = 100
			for n := 7; n < 7+backlog; n++ {
				s.queue.add(n)
			}
			s.selected = map[int]bool{}
			s.listed = map[int]string{7: "first pass"}
			if !tc.drainOnRead {
				s.Drain()
			}
			s.reconcileQueue(loop, ctx)

			if loop.Err() != nil {
				t.Fatal("the reconcile loop waited for its deadline after the drain")
			}
			if !slices.Equal(reads, tc.wantReads) || s.queue.len() != backlog-len(tc.wantReads) {
				t.Fatalf("read issues %v with %d still queued, want reads %v and %d queued",
					reads, s.queue.len(), tc.wantReads, backlog-len(tc.wantReads))
			}
			if tc.drainOnRead && s.seen[7] != s.listed[7] {
				t.Error("the first pass did not finish")
			}
		})
	}
}

func drainFixture() *Kindling {
	return New(&config.Config{Slots: 2}, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func startJob(t *testing.T, s *Kindling, ctx context.Context, n int, run func(context.Context) error) {
	t.Helper()
	o := observed{issue: github.Issue{Number: n}}
	if err := s.start(ctx, o, action{kind: actPlan}, "plan", run); err != nil {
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
	startJob(t, s, ctx, 1, func(ctx context.Context) error {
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
	startJob(t, s, ctx, 2, func(context.Context) error { secondRan = true; return nil })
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
	if n := s.queue.len(); n != 0 {
		t.Errorf("%d issues queued after the drain; a finished job must not be requeued", n)
	}
}

// Without the hard stop reaching jobs, the second signal would wait for them.
func TestHardStopCancelsRunningJobAndReturnsPromptly(t *testing.T) {
	s := drainFixture()
	ctx, kill := context.WithCancel(context.Background())
	started := make(chan struct{})
	stopped := make(chan error, 1)
	startJob(t, s, ctx, 1, func(ctx context.Context) error {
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
