package control

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// updateFixture is a kindling one merge behind the default branch. Builds
// report the commits asked for and run onBuild before returning the binary.
func updateFixture(t *testing.T, onBuild func(context.Context, string) error) (*fixture, string, *[]string) {
	t.Helper()
	return setupUpdateFixture(priorityFixture(t, issue.LabelTask), onBuild)
}

func setupUpdateFixture(f *fixture, onBuild func(context.Context, string) error) (*fixture, string, *[]string) {
	f.s.config().Self.Sources, f.s.config().Self.Update = []string{"kindling/"}, true
	f.s.setBuildCommit(f.repo.Run(f.repo.Origin, "rev-parse", "main"))
	head := f.repo.Commit("main", map[string]string{"kindling/x.go": "package main\n"}, "update kindling")
	built := new([]string)
	f.s.updates.Builder = func(ctx context.Context, commit string) (string, error) {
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
	return "/nix/store/" + issue.ShortSHA(commit) + "/bin/kindling"
}

func (f *fixture) checkBuild() {
	f.t.Helper()
	if err := f.s.checkBuild(f.workContext()); err != nil {
		f.t.Fatal(err)
	}
}

// Reject draining for every merge, treating a busy controller as still idle
// after a build, and overlooking a deadline or an issue that starts waiting
// during the build.
func TestUpdateWaitsUntilItIsDue(t *testing.T) {
	idle := func(s *Kindling) { delete(s.running, 8) }
	waiting := func(s *Kindling) { s.life.awaitingBuild[9] = true }
	admit := func(s *Kindling) { s.running[8] = &attempt.Job{Kind: "implement"} }
	admitWhileWaiting := func(s *Kindling) { admit(s); waiting(s) }
	recentlyBehind := func(s *Kindling) { behindFor(t, s, 15*time.Minute) }
	longBehind := func(s *Kindling) { behindFor(t, s, 30*time.Minute) }
	delayPassed := func(s *Kindling) {
		s.updates.Now = func() time.Time { return time.Now().Add(30 * time.Minute) }
	}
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
		{"the delay has passed", longBehind, nil, true, true},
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
			f.s.inflight.Wait()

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
			if f.s.updates.Failing() {
				t.Errorf("update recorded a failure: %q", f.s.snapshot().Behind)
			}
		})
	}
}

// Reject building for each merge or restarting the update clock on every
// merge, which could defer a switch indefinitely while slots stay full.
func TestUpdateBatchesMergesWhileBusy(t *testing.T) {
	f, _, built := updateFixture(t, nil)
	s := f.s
	now := time.Now()
	s.updates.Now = func() time.Time { return now }
	s.running[8] = &attempt.Job{Kind: "implement"}
	takeSlot(t, s, 8) // the fixture has one slot
	var logs bytes.Buffer
	f.logs.capture(&logs, slog.LevelInfo)

	checkBeforeDue := func() {
		t.Helper()
		f.checkBuild()
		s.inflight.Wait()
		if len(*built) != 0 || s.snapshot().Draining {
			t.Fatalf("built %q or started draining before the delay", *built)
		}
	}
	checkBeforeDue()

	var head string
	for _, file := range []string{"kindling/y.go", "kindling/z.go"} {
		// Age the observation without waiting for a real merge window.
		now = now.Add(10 * time.Minute)
		head = f.repo.Commit("main", map[string]string{file: "package main\n"}, "update kindling")
		checkBeforeDue()
	}

	// Due only when the clock still runs from the first observation.
	now = now.Add(10 * time.Minute)
	f.checkBuild()
	s.inflight.Wait()
	if !slices.Equal(*built, []string{head}) || s.Next() != updateBinary(head) || !s.snapshot().Draining {
		t.Fatalf("built %q and selected %q, want one switch to %s", *built, s.Next(), head)
	}
	if got := strings.Count(logs.String(), "kindling draining:"); got != 1 {
		t.Errorf("drained %d times, want once", got)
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
		f.s.inflight.Wait()
	}

	st := f.s.snapshot()
	if st.Draining || f.s.Next() != "" || len(*built) != 1 {
		t.Fatalf("draining = %v, next = %q, builds = %d; want one build and no switch", st.Draining, f.s.Next(), len(*built))
	}
	if !strings.Contains(st.Behind, "unknown settings") {
		t.Errorf("status hides the failure: %q", st.Behind)
	}

	f.s.updates.Now = func() time.Time { return time.Now().Add(30 * time.Minute) }
	f.checkBuild()
	f.s.inflight.Wait()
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
		// The retry delay has passed, the update delay has not.
		f.s.updates.Now = time.Now
		f.s.mu.Lock()
		f.s.running[8] = &attempt.Job{Kind: "implement"}
		f.s.mu.Unlock()
		return nil
	})

	f.checkBuild()
	f.s.inflight.Wait()
	if !f.s.updates.Failing() {
		t.Fatal("the failed build was not recorded")
	}

	fail = false
	f.s.updates.Now = func() time.Time { return time.Now().Add(30 * time.Minute) }
	f.checkBuild()
	f.s.inflight.Wait()
	if len(*built) != 2 || f.s.Next() != "" || f.s.snapshot().Draining {
		t.Fatal("the successful build should defer the switch")
	}
	if f.s.updates.Failing() {
		t.Error("the run of failures outlived a successful build")
	}
}

// Reject a stop that comes back up on the newer build, before or during its
// drain, and one that waits for a build to finish.
func TestStopAbandonsUpdate(t *testing.T) {
	t.Run("during drain", func(t *testing.T) {
		f, _, _ := updateFixture(t, nil)
		f.checkBuild()
		f.s.inflight.Wait()
		f.s.Stop()
		if next := f.s.Next(); next != "" {
			t.Errorf("a stop during the drain switches to %s", next)
		}
	})

	t.Run("during build", func(t *testing.T) {
		f, _, _ := updateFixture(t, nil)
		f.drainWork()
		building := make(chan struct{})
		f.s.updates.Builder = func(ctx context.Context, _ string) (string, error) {
			close(building)
			<-ctx.Done()
			return "", ctx.Err()
		}
		f.checkBuild()
		<-building
		f.s.Stop()
		done := make(chan struct{})
		go func() { f.s.inflight.Wait(); close(done) }()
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

// Reject an initial build that survives a drain without an operator stop.
func TestDrainAbandonsInitialUpdate(t *testing.T) {
	f, _, _ := updateFixture(t, nil)
	f.drainWork()
	building := make(chan struct{})
	f.s.updates.Builder = func(ctx context.Context, _ string) (string, error) {
		close(building)
		<-ctx.Done()
		return "", ctx.Err()
	}
	f.checkBuild()
	<-building
	f.s.Drain()
	done := make(chan struct{})
	go func() { f.s.inflight.Wait(); close(done) }()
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

// behindFor has the updater observe source changes that it first saw d ago.
func behindFor(t *testing.T, s *Kindling, d time.Duration) {
	t.Helper()
	now := s.updates.Now
	s.updates.Now = func() time.Time { return time.Now().Add(-d) }
	defer func() { s.updates.Now = now }()
	if _, err := s.updates.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
}
