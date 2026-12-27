package control

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// updateFixture is a kindling one merge behind the default branch. Builds
// report the commits asked for and run onBuild before returning the binary.
func updateFixture(t *testing.T, onBuild func(context.Context, string) error) (*fixture, string, *[]string) {
	t.Helper()
	return setupUpdateFixture(priorityFixture(t, labelTask), onBuild)
}

func setupUpdateFixture(f *fixture, onBuild func(context.Context, string) error) (*fixture, string, *[]string) {
	f.s.config().Self.Sources, f.s.config().Self.Update = []string{"kindling/"}, true
	f.s.setBuildCommit(f.repo.run(f.repo.origin, "rev-parse", "main"))
	head := f.repo.commit("main", map[string]string{"kindling/x.go": "package main\n"}, "update kindling")
	built := new([]string)
	f.s.buildUpdate = func(ctx context.Context, commit string) (string, error) {
		*built = append(*built, commit)
		if onBuild != nil {
			if err := onBuild(ctx, commit); err != nil {
				return "", err
			}
		}
		return updateBinary(commit), nil
	}
	return f, head, built
}

func updateBinary(commit string) string {
	return "/nix/store/" + shortSHA(commit) + "/bin/kindling"
}

func (f *fixture) checkBuild() {
	f.t.Helper()
	if err := f.s.checkBuild(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

// Reject aborting rebuild observation or skipping later blockers after a deletion.
func TestObserveRebuildSkipsDeletedBlocker(t *testing.T) {
	f, merged, _ := updateFixture(t, nil)
	grant := Attempt{Role: roleKindling, Outcome: outcomeDeferred, Blockers: []int{32}}
	o := observed{ledger: Ledger{Attempts: []Attempt{grant}}}
	ctx := context.Background()
	need, err := f.s.observeRebuild(ctx, o)
	if need != nil || err != nil {
		t.Fatalf("rebuild need = %+v, error = %v, want neither", need, err)
	}

	f.add(github.Issue{Number: 39, State: "closed"})
	f.edit(func(st *ghState) {
		pr := openPR(merged, false)
		pr.Head.Ref, pr.State = branchName(39), "closed"
		pr.Merged, pr.MergeCommitSHA = true, merged
		st.OtherPRs = []github.PR{*pr}
	})
	o.ledger.Attempts[0].Blockers = []int{32, 39}
	need, err = f.s.observeRebuild(ctx, o)
	if err != nil || need == nil || need.blocker != 39 || need.merged != merged {
		t.Fatalf("rebuild need = %+v, error = %v, want the merge for #39", need, err)
	}
}

// Reject draining for every merge, treating a busy controller as still idle
// after a build, and overlooking a deadline or an issue that starts waiting
// during the build.
func TestUpdateWaitsUntilItIsDue(t *testing.T) {
	idle := func(s *Kindling) { delete(s.running, 8) }
	waiting := func(s *Kindling) { s.awaitingBuild[9] = true }
	admit := func(s *Kindling) { s.running[8] = &job{Kind: "implement"} }
	admitWhileWaiting := func(s *Kindling) { admit(s); waiting(s) }
	recentlyBehind := func(s *Kindling) { s.behindSince = time.Now().Add(-updateDelay / 2) }
	delayPassed := func(s *Kindling) { s.behindSince = time.Now().Add(-updateDelay) }
	for _, tc := range []struct {
		name      string
		before    func(*Kindling)
		during    func(*Kindling)
		wantBuild bool
		wantDrain bool
	}{
		{"jobs run and nothing waits", nil, nil, false, false},
		{"behind for less than the delay with jobs running", recentlyBehind, nil, false, false},
		{"an issue waits for the build", waiting, nil, true, true},
		{"no job runs", idle, nil, true, true},
		{"a job starts during the build", idle, admit, true, false},
		{"a job starts while an issue waits", func(s *Kindling) { idle(s); waiting(s) }, admit, true, true},
		{"a job starts and an issue begins waiting", idle, admitWhileWaiting, true, true},
		{"the delay has passed", delayPassed, nil, true, true},
		{"a job starts and the delay passes", idle, func(s *Kindling) { admit(s); delayPassed(s) }, true, true},
		{"updates are off", func(s *Kindling) { s.config().Self.Update = false; idle(s) }, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *fixture
			f, head, built := updateFixture(t, func(context.Context, string) error {
				if tc.during != nil {
					f.s.mu.Lock()
					tc.during(f.s)
					f.s.mu.Unlock()
				}
				return nil
			})
			admit(f.s)
			if tc.before != nil {
				tc.before(f.s)
			}

			f.checkBuild()
			f.s.jobs.Wait()

			if got := f.s.Next() != ""; got != tc.wantDrain || f.s.snapshot().Draining != tc.wantDrain {
				t.Fatalf("switching = %v, draining = %v, want %v", got, f.s.snapshot().Draining, tc.wantDrain)
			}
			var want []string
			if tc.wantBuild {
				want = []string{head}
			}
			if !slices.Equal(*built, want) {
				t.Errorf("built %q, want %q", *built, want)
			}
			if !f.s.updateFailed.IsZero() || f.s.updateError != "" {
				t.Errorf("update recorded a failure: %s", f.s.updateError)
			}
		})
	}
}

// Reject building for each merge or restarting the update clock on every
// merge, which could defer a switch indefinitely while slots stay full.
func TestUpdateBatchesMergesWhileBusy(t *testing.T) {
	f, _, built := updateFixture(t, nil)
	s := f.s
	s.running[8] = &job{Kind: "implement"}
	s.holdLocked(8) // the fixture has one slot
	var logs bytes.Buffer
	s.log = slog.New(slog.NewTextHandler(&logs, nil))

	checkBeforeDue := func() {
		t.Helper()
		f.checkBuild()
		s.jobs.Wait()
		if len(*built) != 0 || s.snapshot().Draining {
			t.Fatalf("built %q or started draining before the delay", *built)
		}
	}
	checkBeforeDue()
	if s.behindSince.IsZero() {
		t.Fatal("first source change did not start the update clock")
	}

	var head string
	for _, file := range []string{"kindling/y.go", "kindling/z.go"} {
		// Age the observation without waiting for a real merge window.
		first := s.behindSince.Add(-updateDelay / 4)
		s.behindSince = first
		head = f.repo.commit("main", map[string]string{file: "package main\n"}, "update kindling")
		checkBeforeDue()
		if !s.behindSince.Equal(first) {
			t.Fatalf("a later merge moved the first observation from %v to %v", first, s.behindSince)
		}
	}

	s.behindSince = time.Now().Add(-30 * time.Minute)
	f.checkBuild()
	s.jobs.Wait()
	s.rebuildAfterDrain(t.Context())
	if !slices.Equal(*built, []string{head}) || s.Next() != updateBinary(head) || !s.snapshot().Draining {
		t.Fatalf("built %q and selected %q, want one switch to %s", *built, s.Next(), head)
	}
	if got := strings.Count(logs.String(), "kindling draining;"); got != 1 {
		t.Errorf("drained %d times, want once", got)
	}
}

// Reject using the deadline of a reverted source change for a later change.
func TestUpdateClearsDelayWhenSourcesMatch(t *testing.T) {
	f, head, built := updateFixture(t, nil)
	f.s.running[8] = &job{Kind: "implement"}
	f.checkBuild()
	f.s.jobs.Wait()
	f.s.behindSince = time.Now().Add(-updateDelay)
	f.repo.run(f.repo.origin, "revert", "--no-edit", head)
	f.checkBuild()
	if !f.s.behindSince.IsZero() {
		t.Fatal("matching sources kept the old update deadline")
	}

	f.repo.commit("main", map[string]string{"kindling/y.go": "package main\n"}, "update kindling again")
	f.checkBuild()
	f.s.jobs.Wait()
	if len(*built) != 0 || f.s.snapshot().Draining {
		t.Fatal("new source change used the previous update deadline")
	}
}

// Reject a failed build that stops the running kindling, hides its failure or
// is repeated on every poll.
func TestFailedUpdateKeepsRunning(t *testing.T) {
	f, _, built := updateFixture(t, func(context.Context, string) error {
		return errors.New("start-up check: unknown settings")
	})

	for range 2 {
		f.checkBuild()
		f.s.jobs.Wait()
	}

	st := f.s.snapshot()
	if st.Draining || f.s.Next() != "" || len(*built) != 1 {
		t.Fatalf("draining = %v, next = %q, builds = %d; want one build and no switch", st.Draining, f.s.Next(), len(*built))
	}
	if !strings.Contains(st.Behind, "unknown settings") {
		t.Errorf("status hides the failure: %q", st.Behind)
	}

	f.s.updateFailed = time.Now().Add(-updateRetry)
	f.checkBuild()
	f.s.jobs.Wait()
	if len(*built) != 2 {
		t.Errorf("builds = %d, want a retry once the delay has passed", len(*built))
	}
}

// Reject keeping a run of failures after a successful build whose switch
// was deferred because a job started during the build.
func TestSuccessfulUpdateClearsFailuresBeforeSwitch(t *testing.T) {
	var f *fixture
	fail := true
	f, _, built := updateFixture(t, func(context.Context, string) error {
		if fail {
			return errors.New("start-up check: unknown settings")
		}
		f.s.mu.Lock()
		f.s.running[8] = &job{Kind: "implement"}
		f.s.mu.Unlock()
		return nil
	})

	f.checkBuild()
	f.s.jobs.Wait()
	if got := len(f.s.updateFailures); got != 1 {
		t.Fatalf("failures = %d, want one", got)
	}

	fail = false
	f.s.updateFailed = time.Now().Add(-updateRetry)
	f.checkBuild()
	f.s.jobs.Wait()
	if len(*built) != 2 || f.s.Next() != "" || f.s.snapshot().Draining {
		t.Fatal("the successful build should defer the switch")
	}
	if got := len(f.s.updateFailures); got != 0 {
		t.Errorf("failures = %d after a successful build, want none", got)
	}
}

// Reject rebuilding for an unrelated merge, switching to a failed build,
// and building repeatedly when another merge lands during the second build.
func TestRebuildAfterDrain(t *testing.T) {
	for _, tc := range []struct {
		name     string
		path     string
		buildErr error
		merge    bool
	}{
		{name: "no merge during the drain"},
		{name: "unrelated merge during the drain", path: "docs/x.md"},
		{name: "source merge during the drain", path: "kindling/y.go"},
		{name: "second build fails", path: "kindling/y.go", buildErr: errors.New("build failed")},
		{name: "second check fails", path: "kindling/y.go", buildErr: errors.New("start-up check failed")},
		{name: "merge during the second build", path: "kindling/y.go", merge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *fixture
			var head2 string
			f, head, built := updateFixture(t, func(_ context.Context, commit string) error {
				if commit != head2 {
					return nil
				}
				if tc.merge {
					f.repo.commit("main", map[string]string{"kindling/z.go": "package main\n"}, "merge during the second build")
				}
				return tc.buildErr
			})
			var logs bytes.Buffer
			f.s.log = slog.New(slog.NewTextHandler(&logs, nil))
			f.checkBuild()
			f.s.jobs.Wait()
			if f.s.Next() != updateBinary(head) || !f.s.snapshot().Draining {
				t.Fatal("the first build did not start the drain")
			}
			if tc.path != "" {
				head2 = f.repo.commit("main", map[string]string{tc.path: "new content\n"}, "merge during the drain")
			}

			f.s.rebuildAfterDrain(context.Background())

			wantBuilt, wantNext := []string{head}, updateBinary(head)
			if tc.path == "kindling/y.go" {
				wantBuilt = append(wantBuilt, head2)
				if tc.buildErr == nil {
					wantNext = updateBinary(head2)
				}
			}
			if !slices.Equal(*built, wantBuilt) || f.s.Next() != wantNext {
				t.Errorf("built %q and selected %q, want builds %q and binary %q", *built, f.s.Next(), wantBuilt, wantNext)
			}
			if strings.Count(logs.String(), "kindling draining;") != 1 {
				t.Errorf("want one drain, got logs:\n%s", &logs)
			}
			if tc.buildErr != nil && !strings.Contains(logs.String(), tc.buildErr.Error()) {
				t.Errorf("missing second build failure in logs:\n%s", &logs)
			}
		})
	}
}

// Reject dropping the lifecycle signal, timeout, parent, or caller cancellation.
func TestUpdateContext(t *testing.T) {
	assertCanceled := func(t *testing.T, ctx context.Context) {
		t.Helper()
		select {
		case <-ctx.Done():
			if err := ctx.Err(); err != context.Canceled {
				t.Fatalf("context error = %v, want %v", err, context.Canceled)
			}
		case <-time.After(time.Second):
			t.Fatal("context was not canceled")
		}
	}

	t.Run("lifecycle signal", func(t *testing.T) {
		done := make(chan struct{})
		ctx, cancel := updateContext(context.Background(), done)
		defer cancel()
		close(done)
		assertCanceled(t, ctx)
	})

	t.Run("timeout and parent", func(t *testing.T) {
		parent, cancelParent := context.WithCancel(context.Background())
		defer cancelParent()
		ctx, cancel := updateContext(parent, make(chan struct{}))
		defer cancel()
		latest := time.Now().Add(updateTimeout)
		if deadline, ok := ctx.Deadline(); !ok || deadline.After(latest) {
			t.Fatalf("deadline = %v (present %t), want a deadline by %v", deadline, ok, latest)
		}
		cancelParent()
		assertCanceled(t, ctx)
	})

	t.Run("caller cancellation", func(t *testing.T) {
		ctx, cancel := updateContext(context.Background(), make(chan struct{}))
		cancel()
		assertCanceled(t, ctx)
	})
}

// Reject a stop that comes back up on the newer build, before or during its
// drain, and one that waits for a build to finish.
func TestStopAbandonsUpdate(t *testing.T) {
	t.Run("during drain", func(t *testing.T) {
		f, _, _ := updateFixture(t, nil)
		f.checkBuild()
		f.s.jobs.Wait()
		f.s.Stop()
		if next := f.s.Next(); next != "" {
			t.Errorf("a stop during the drain switches to %s", next)
		}
	})

	t.Run("during build", func(t *testing.T) {
		f, _, _ := updateFixture(t, nil)
		building := make(chan struct{})
		f.s.buildUpdate = func(ctx context.Context, _ string) (string, error) {
			close(building)
			<-ctx.Done()
			return "", ctx.Err()
		}
		f.checkBuild()
		<-building
		f.s.Stop()
		done := make(chan struct{})
		go func() { f.s.jobs.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the stop waited for the build")
		}
		if next := f.s.Next(); next != "" {
			t.Errorf("a stop during the build switches to %s", next)
		}
	})
}

// Reject an initial update that watches s.stop in place of s.drained.
func TestDrainAbandonsInitialUpdate(t *testing.T) {
	f, _, _ := updateFixture(t, nil)
	building := make(chan struct{})
	f.s.buildUpdate = func(ctx context.Context, _ string) (string, error) {
		close(building)
		<-ctx.Done()
		return "", ctx.Err()
	}
	f.checkBuild()
	<-building
	f.s.Drain()
	done := make(chan struct{})
	go func() { f.s.jobs.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		f.s.Stop()
		t.Fatal("the drain did not cancel the initial build")
	}
	if next := f.s.Next(); next != "" {
		t.Errorf("a drain during the initial build switches to %s", next)
	}
}

// Reject using the already closed drain signal to cancel the second build,
// or leaving it running when the operator stops kindling.
func TestStopAbandonsRebuildAfterDrain(t *testing.T) {
	f, _, _ := updateFixture(t, nil)
	f.checkBuild()
	f.s.jobs.Wait()
	head2 := f.repo.commit("main", map[string]string{"kindling/y.go": "package main\n"}, "merge during the drain")
	building := make(chan context.Context, 1)
	f.s.buildUpdate = func(ctx context.Context, commit string) (string, error) {
		if commit != head2 {
			t.Errorf("building %s, want %s", commit, head2)
		}
		building <- ctx
		<-ctx.Done()
		return "", ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.s.rebuildAfterDrain(ctx)
	}()
	select {
	case buildCtx := <-building:
		if err := buildCtx.Err(); err != nil {
			t.Fatalf("the second build started with a cancelled context: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second build did not start")
	}

	f.s.Stop()
	f.s.Stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop waited for the second build")
	}
	if next := f.s.Next(); next != "" {
		t.Errorf("a stop during the second build switches to %s", next)
	}
}

// Reject an uncancellable mirror wait, including a context check followed by a
// blocking lock acquisition.
func TestStopAbandonsRebuildAfterDrainWaitingForMirror(t *testing.T) {
	// The process-wide stack must only contain this test's mirror refresh.
	f := setupPriorityFixture(newSerialFixture(t, labelTask))
	_, head, built := setupUpdateFixture(f, nil)
	f.checkBuild()
	f.s.jobs.Wait()
	f.repo.commit("main", map[string]string{"kindling/y.go": "package main\n"}, "merge during the drain")
	unlock, err := f.s.ws.lockMirror(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.s.rebuildAfterDrain(context.Background())
	}()

	// Wait until the refresh has reached the lock with a live context. Stopping
	// earlier could let it skip the refresh or pass with a pre-lock check alone.
	stack := make([]byte, 64<<10)
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := runtime.Stack(stack, true)
		if n == len(stack) {
			// Parallel tests paused by testing also appear in the stack dump.
			stack = make([]byte, 2*len(stack))
			continue
		}
		waiting := false
		for goroutine := range bytes.SplitSeq(stack[:n], []byte("\n\n")) {
			state, _, _ := bytes.Cut(goroutine, []byte("\n"))
			if (bytes.Contains(state, []byte("[select]")) || bytes.Contains(state, []byte("[sync.Mutex.Lock]"))) &&
				bytes.Contains(goroutine, []byte("(*workspace).sync(")) {
				waiting = true
				break
			}
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the refresh did not wait for the mirror")
		}
		time.Sleep(time.Millisecond)
	}

	f.s.Stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop waited for the mirror")
	}
	if !slices.Equal(*built, []string{head}) {
		t.Errorf("built %q, want only the first build %s", *built, head)
	}
	if next := f.s.Next(); next != "" {
		t.Errorf("a stop during the refresh switches to %s", next)
	}
}
